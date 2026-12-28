package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"math"
	"strings"
	"sync"

	"lumichera_media_ffmpeg/internal/ffmpeg"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/imagecoder"
	"lumichera_media_ffmpeg/internal/ffmpeg/transcoder"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
	"lumichera_media_ffmpeg/internal/sdk/core/gpudetect"
	gpuv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/gpu/v1"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	MediaProtocolVersion = "1"
	CacheEpoch           = "v1"
)

// CallbackConnProvider 从 ServerSession 借出反向 mTLS gRPC 连接（供 MediaSource 和 HostGPU 复用）。
type CallbackConnProvider interface {
	MediaSourceClient() (mediav1.MediaSourceClient, func(), error)
	HostGPUClient() (gpuv1.HostGPUClient, func(), error)
}

// MediaServer 实现 mediav1.MediaProcessorServer（纯 FFmpeg/Go 实现，零 libvips 依赖）。
type MediaServer struct {
	mediav1.UnimplementedMediaProcessorServer

	pluginID  string
	version   string
	callbacks CallbackConnProvider
	limiter   *ConcurrencyLimiter
}

func NewMediaServer(pluginID, version string, callbacks CallbackConnProvider) *MediaServer {
	var gpuProvider GPUClientProvider
	if callbacks != nil {
		gpuProvider = callbacks.HostGPUClient
	}
	return &MediaServer{
		pluginID:  pluginID,
		version:   version,
		callbacks: callbacks,
		limiter:   NewConcurrencyLimiter(pluginID, gpuProvider),
	}
}

func (s *MediaServer) Limiter() *ConcurrencyLimiter {
	return s.limiter
}

func (s *MediaServer) GetCapabilities(context.Context, *mediav1.GetCapabilitiesRequest) (*mediav1.GetCapabilitiesResponse, error) {
	hwNames := gpudetect.GetCandidateHardwareDeviceNames()
	supportedHW := make([]string, 0, len(hwNames))
	for _, name := range hwNames {
		if astiav.FindHardwareDeviceTypeByName(name) != astiav.HardwareDeviceTypeNone {
			supportedHW = append(supportedHW, name)
		}
	}
	settings := s.limiter.Settings()
	maxConc := settings.HWConcurrency + settings.SWConcurrency
	if maxConc < 1 {
		maxConc = 1
	}
	return &mediav1.GetCapabilitiesResponse{
		MediaProtocolVersion: MediaProtocolVersion,
		PluginId:             s.pluginID,
		Version:              s.version,
		MaxConcurrency:       int32(maxConc),
		Video: &mediav1.VideoCapabilities{
			InputContainers:    []string{"mp4", "mov", "mkv", "webm", "avi", "flv", "ts", "m4v", "3gp", "wmv"},
			InputVideoCodecs:   []string{"h264", "hevc", "vp8", "vp9", "av1", "mpeg4", "mpeg2video"},
			InputAudioCodecs:   []string{"aac", "mp3", "opus", "vorbis", "flac", "ac3", "pcm_s16le"},
			OutputContainers:   []string{"mpegts"},
			VideoEncoders:      []string{"h264", "hevc", "vp9"},
			PixelFormats:       []string{"yuv420p", "nv12", "rgba"},
			HardwareTypes:      supportedHW,
			Operations:         []string{"video.probe", "video.extract_frame", "video.transcode_segment"},
			FrameOutputFormats: []string{"png"},
			CacheEpoch:         CacheEpoch,
		},
		AvailableHardwareDevices: supportedHW,
	}, nil
}

func (s *MediaServer) ConfigureSession(_ context.Context, req *mediav1.ConfigureSessionRequest) (*mediav1.ConfigureSessionResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "configure request is nil")
	}
	err := s.limiter.Configure(SessionSettings{
		Mode:          req.GetGpuSchedulerMode(),
		HWConcurrency: int(req.GetVideoHwConcurrency()),
		SWConcurrency: int(req.GetVideoSwConcurrency()),
		GPUAuthorized: req.GetGpuAuthorized(),
	})
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &mediav1.ConfigureSessionResponse{Accepted: true}, nil
}

func (s *MediaServer) openSourceReader(ctx context.Context, desc *mediav1.SourceDescriptor) (*RemoteSourceReader, func(), error) {
	if s.callbacks == nil {
		return nil, nil, status.Error(codes.FailedPrecondition, "callback provider not configured")
	}
	client, releaseConn, err := s.callbacks.MediaSourceClient()
	if err != nil {
		return nil, nil, status.Errorf(codes.Unavailable, "callback source client unavailable: %v", err)
	}
	reader, err := NewRemoteSourceReader(ctx, client, desc)
	if err != nil {
		releaseConn()
		return nil, nil, status.Errorf(codes.InvalidArgument, "invalid source descriptor: %v", err)
	}
	cleanup := func() {
		_ = reader.Close()
		releaseConn()
	}
	return reader, cleanup, nil
}

func (s *MediaServer) Probe(ctx context.Context, req *mediav1.ProbeRequest) (*mediav1.ProbeResponse, error) {
	if req == nil || req.GetSource() == nil {
		return nil, status.Error(codes.InvalidArgument, "source is required")
	}
	utils.ActiveLog()

	reader, cleanup, err := s.openSourceReader(ctx, req.GetSource())
	if err != nil {
		return nil, err
	}
	defer cleanup()

	var ioHandler wrapper.IOHandler = reader
	codecGen := ffmpeg.NewDefaultCodecGenerator("h264")
	file, err := wrapper.NewFile(&ioHandler, "", nil, codecGen, 0, 0)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create probe file: %v", err)
	}
	defer file.Close()

	inputCtx, err := file.OpenInputFile(nil, nil)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "open input for probe failed: %v", err)
	}
	defer inputCtx.CloseInput()

	videoCodec, audioCodec := inputCtx.HtmlCodecs()
	duration := float64(inputCtx.Context().Duration()) / float64(astiav.TimeBase)
	if duration < 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		duration = 0
	}

	var width, height int32
	var bitRate int64
	var fps float64
	rotation := 0.0
	if videoCtx := inputCtx.FindCodecContext(astiav.MediaTypeVideo); videoCtx != nil {
		if cc := videoCtx.CodecContext(); cc != nil {
			width = int32(cc.Width())
			height = int32(cc.Height())
			bitRate = cc.BitRate()
			fr := cc.Framerate()
			if fr.Den() > 0 && fr.Num() > 0 {
				fps = float64(fr.Num()) / float64(fr.Den())
			}
		}
		if r, rErr := inputCtx.Rotation(); rErr == nil {
			rotation = r
		}
	}
	if bitRate <= 0 && inputCtx.Context() != nil {
		bitRate = inputCtx.Context().BitRate()
	}

	return &mediav1.ProbeResponse{
		DurationSeconds: duration,
		VideoCodec:      videoCodec,
		AudioCodec:      audioCodec,
		Width:           width,
		Height:          height,
		RotationDegrees: rotation,
		BitRate:         bitRate,
		Fps:             fps,
		ProviderVersion: s.version,
		CacheEpoch:      CacheEpoch,
	}, nil
}

func (s *MediaServer) ExtractFrame(req *mediav1.ExtractFrameRequest, stream mediav1.MediaProcessor_ExtractFrameServer) error {
	if req == nil || req.GetSource() == nil {
		return status.Error(codes.InvalidArgument, "source is required")
	}
	utils.ActiveLog()
	ctx := stream.Context()

	reader, cleanup, err := s.openSourceReader(ctx, req.GetSource())
	if err != nil {
		return err
	}
	defer cleanup()

	img, rotation, err := s.extractFrameWithFallback(ctx, reader, int(req.GetTimestampSeconds()), req.GetHints())
	if err != nil {
		return status.Errorf(codes.Internal, "extract frame failed: %v", err)
	}
	if img == nil || img.Bounds().Empty() {
		return status.Error(codes.Internal, "extracted frame is empty")
	}

	// 插件侧直接按 displayMatrix 旋转为正向图像并以无损 PNG 返回，零 libvips 依赖。
	upright := rotateImageIfNeeded(img, rotation)
	var buf bytes.Buffer
	if err := png.Encode(&buf, upright); err != nil {
		return status.Errorf(codes.Internal, "encode png failed: %v", err)
	}

	bounds := upright.Bounds()
	if err := stream.Send(&mediav1.ExtractFrameChunk{
		Payload: &mediav1.ExtractFrameChunk_Header{
			Header: &mediav1.ExtractFrameHeader{
				Format:          "png",
				Width:           int32(bounds.Dx()),
				Height:          int32(bounds.Dy()),
				RotationApplied: true,
				ProviderVersion: s.version,
			},
		},
	}); err != nil {
		return err
	}

	data := buf.Bytes()
	for len(data) > 0 {
		n := len(data)
		if n > streamChunkBytes {
			n = streamChunkBytes
		}
		chunk := make([]byte, n)
		copy(chunk, data[:n])
		if err := stream.Send(&mediav1.ExtractFrameChunk{
			Payload: &mediav1.ExtractFrameChunk_Data{Data: chunk},
		}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func (s *MediaServer) extractFrameWithFallback(ctx context.Context, reader *RemoteSourceReader, startTime int, hints *mediav1.GPUDispatchHints) (image.Image, float64, error) {
	// 1. 优先尝试硬件解码路径
	hwLease, hwErr := s.limiter.AcquireHardware(ctx, HardwareAcquireRequest{
		Workload:      "video_preview",
		NeedDecode:    true,
		NeedEncode:    false,
		VRAMBytes:     defaultPreviewVRAM,
		Hints:         hints,
		AllowFallback: true,
	})
	if hwErr == nil {
		img, rot, silentSW, err := s.runExtractFrameOnce(ctx, reader, startTime, hwLease)
		if err == nil && !silentSW {
			return img, rot, nil
		}
		if err != nil {
			log.Printf("media: hardware extract frame failed, falling back to software: %v", err)
		}
		// 无论是硬件失败还是静默回退软件，都已在 runExtractFrameOnce 中严格按序释放硬件上下文与租约；
		// 复位输入指针后走一次纯软件解码。
		if _, seekErr := reader.Seek(0, 0); seekErr != nil {
			return nil, 0, fmt.Errorf("rewind input for software preview failed: %w", seekErr)
		}
	} else if !errors.Is(hwErr, ErrGPUFallbackToSoftware) {
		return nil, 0, hwErr
	}

	// 2. 纯软件解码路径（受 swSem 约束，绝不叠加硬件 OOM 标注）
	swRelease, err := s.limiter.AcquireSoftware(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer swRelease()
	img, rot, _, err := s.runExtractFrameOnce(ctx, reader, startTime, nil)
	return img, rot, err
}

func (s *MediaServer) runExtractFrameOnce(
	ctx context.Context,
	reader *RemoteSourceReader,
	startTime int,
	hwLease *HardwareLeaseHandle,
) (img image.Image, rotation float64, silentSW bool, err error) {
	useHW := hwLease != nil
	var hwCtx *wrapper.HardwareDeviceContext
	var scope *utils.OOMScope

	// 严格释放顺序：先关闭解码器/输入上下文 -> 再销毁硬件设备上下文 -> 最后释放 GPU 租约/hwSem。
	defer func() {
		if scope != nil {
			scope.Close()
		}
		if hwCtx != nil {
			hwCtx.Free()
			hwCtx = nil
		}
		if hwLease != nil {
			hwLease.Release()
		}
	}()

	if useHW {
		scope = utils.NewOOMScope()
		hwCtx, err = createHardwareContextForLease(hwLease)
		if err != nil {
			return nil, 0, false, err
		}
		if hwCtx == nil {
			// 无可用硬件设备：立即触发静默回退，退出 defer 释放硬件租约后转入 swSem。
			return nil, 0, true, nil
		}
		scope.BindPointer(hwCtx.DataPointer())
	}

	var ioHandler wrapper.IOHandler = reader
	videoMediaType := astiav.MediaTypeVideo
	codecGen := ffmpeg.NewDefaultCodecGenerator("h264")
	transFile, err := wrapper.NewFile(&ioHandler, "", &videoMediaType, codecGen, startTime, 0)
	if err != nil {
		return nil, 0, false, err
	}

	inputCtx, err := transFile.OpenInputFile(hwCtx, nil)
	if err != nil {
		if useHW {
			return nil, 0, false, utils.AnnotateHardwareErrorForScope(scope, true, err)
		}
		return nil, 0, false, err
	}
	defer inputCtx.CloseInput()

	if videoCtx := inputCtx.FindCodecContext(astiav.MediaTypeVideo); videoCtx != nil {
		if scope != nil && videoCtx.CodecContext() != nil {
			scope.BindPointer(videoCtx.CodecContext().UnsafePointer())
		}
		// 检查双侧静默回退（预览仅涉及解码）：声明用硬件但解码实际命中软件时，
		// 立即中止当前尝试并按序销毁硬件上下文 -> 释放租约 -> 转入 swSem 软件执行。
		if useHW && !videoCtx.UseHardware() {
			return nil, 0, true, nil
		}
	}

	if r, rErr := inputCtx.Rotation(); rErr == nil {
		rotation = r
	}

	imgChan := make(chan image.Image, 1)
	decoder := imagecoder.NewToImageDecoderContext(inputCtx, hwCtx, imgChan, 1, 1, 0, astiav.PixelFormatRgba)
	if startTime > 0 {
		decoder.SetTargetTimestamp(float64(startTime))
	}
	decodeErr := decoder.DecodeToImage()
	close(imgChan)

	if decodeErr != nil {
		if useHW {
			return nil, 0, false, utils.AnnotateHardwareErrorForScope(scope, true, decodeErr)
		}
		return nil, 0, false, decodeErr
	}

	select {
	case img = <-imgChan:
		return img, rotation, false, nil
	case <-ctx.Done():
		return nil, 0, false, ctx.Err()
	}
}

func (s *MediaServer) TranscodeSegment(req *mediav1.TranscodeSegmentRequest, stream mediav1.MediaProcessor_TranscodeSegmentServer) error {
	if req == nil || req.GetSource() == nil {
		return status.Error(codes.InvalidArgument, "source is required")
	}
	utils.ActiveLog()
	ctx := stream.Context()

	reader, cleanup, err := s.openSourceReader(ctx, req.GetSource())
	if err != nil {
		return err
	}
	defer cleanup()

	outFormat := strings.ToLower(strings.TrimSpace(req.GetOutputContainer()))
	if outFormat == "" {
		outFormat = "mpegts"
	}
	if outFormat != "mpegts" {
		return status.Errorf(codes.InvalidArgument, "unsupported output container %q; only mpegts is supported", outFormat)
	}

	var usedHW bool
	var hwDeviceName string

	writer := NewSegmentStreamWriter(outFormat, func() error {
		return stream.Send(&mediav1.TranscodeSegmentChunk{
			Payload: &mediav1.TranscodeSegmentChunk_Header{
				Header: &mediav1.TranscodeSegmentHeader{
					UsedHardware:    usedHW,
					HardwareDevice:  hwDeviceName,
					ProviderVersion: s.version,
				},
			},
		})
	}, func(chunk []byte) error {
		return stream.Send(&mediav1.TranscodeSegmentChunk{
			Payload: &mediav1.TranscodeSegmentChunk_Data{Data: chunk},
		})
	})
	defer writer.Close()

	// 1. 优先尝试硬件转码
	hwLease, hwErr := s.limiter.AcquireHardware(ctx, HardwareAcquireRequest{
		Workload:      "video_transcode",
		NeedDecode:    true,
		NeedEncode:    true,
		VRAMBytes:     defaultTranscodeVRAM,
		Hints:         req.GetHints(),
		AllowFallback: true,
	})

	needSoftware := false
	if hwErr == nil {
		attemptUsedHW, devName, silentSW, runErr := s.runTranscodeOnce(ctx, req, reader, writer, hwLease, func(u bool, d string) {
			usedHW = u
			hwDeviceName = d
		})
		if runErr == nil && !silentSW {
			return s.sendTranscodeFooter(stream, writer.BytesWritten())
		}
		if silentSW {
			// 双侧静默回退软件：硬件上下文与租约已在 runTranscodeOnce defer 中严格释放，进入 swSem 软件转码。
			needSoftware = true
		} else if attemptUsedHW && writer.CanRollback() {
			log.Printf("media: hardware transcode failed before output (retry software): %v", runErr)
			needSoftware = true
		} else {
			return status.Errorf(codes.Internal, "transcode segment failed: %v", runErr)
		}
		_ = devName
	} else if errors.Is(hwErr, ErrGPUFallbackToSoftware) {
		needSoftware = true
	} else {
		return status.Errorf(codes.Unavailable, "acquire hardware failed: %v", hwErr)
	}

	if needSoftware {
		if _, seekErr := reader.Seek(0, 0); seekErr != nil {
			return status.Errorf(codes.Internal, "rewind input for software retry failed: %v", seekErr)
		}
		swRelease, swErr := s.limiter.AcquireSoftware(ctx)
		if swErr != nil {
			return status.Errorf(codes.Canceled, "acquire software slot failed: %v", swErr)
		}
		defer swRelease()

		usedHW = false
		hwDeviceName = ""
		_, _, _, runErr := s.runTranscodeOnce(ctx, req, reader, writer, nil, func(u bool, d string) {
			usedHW = u
			hwDeviceName = d
		})
		if runErr != nil {
			return status.Errorf(codes.Internal, "software transcode failed: %v", runErr)
		}
	}

	return s.sendTranscodeFooter(stream, writer.BytesWritten())
}

func (s *MediaServer) sendTranscodeFooter(stream mediav1.MediaProcessor_TranscodeSegmentServer, bytesWritten int64) error {
	return stream.Send(&mediav1.TranscodeSegmentChunk{
		Payload: &mediav1.TranscodeSegmentChunk_Footer{
			Footer: &mediav1.TranscodeSegmentFooter{
				BytesWritten: bytesWritten,
			},
		},
	})
}

func (s *MediaServer) runTranscodeOnce(
	ctx context.Context,
	req *mediav1.TranscodeSegmentRequest,
	reader *RemoteSourceReader,
	writer *SegmentStreamWriter,
	hwLease *HardwareLeaseHandle,
	setHeaderMeta func(usedHW bool, devName string),
) (attemptedHW bool, devName string, silentSW bool, err error) {
	useHW := hwLease != nil
	var hwCtx *wrapper.HardwareDeviceContext
	var scope *utils.OOMScope

	defer func() {
		if scope != nil {
			scope.Close()
		}
		if hwCtx != nil {
			hwCtx.Free()
			hwCtx = nil
		}
		if hwLease != nil {
			hwLease.Release()
		}
	}()

	if useHW {
		scope = utils.NewOOMScope()
		hwCtx, err = createHardwareContextForLease(hwLease)
		if err != nil {
			return true, "", false, err
		}
		if hwCtx == nil {
			return false, "", true, nil
		}
		scope.BindPointer(hwCtx.DataPointer())
		devName = hwCtx.Type().Name()
	}

	targetCodec := strings.TrimSpace(req.GetTargetCodec())
	if targetCodec == "" {
		targetCodec = "h264"
	}

	var inIO wrapper.IOHandler = reader
	var outIO wrapper.IOHandler = writer
	codecGen := ffmpeg.NewDefaultCodecGenerator(targetCodec)
	transFile, err := wrapper.NewFile(&inIO, &outIO, nil, codecGen, int(req.GetStartTimeSeconds()), int(req.GetDurationSeconds()))
	if err != nil {
		return useHW, devName, false, err
	}

	inputCtx, err := transFile.OpenInputFile(hwCtx, nil)
	if err != nil {
		if useHW {
			return true, devName, false, utils.AnnotateHardwareErrorForScope(scope, true, err)
		}
		return false, "", false, err
	}
	defer inputCtx.CloseInput()

	headerOutOpts := map[string]string{
		"bsf:v":        "null",
		"mpegts_flags": "resend_headers",
	}
	outputCtx, err := transFile.OpenOutputFile(hwCtx, *inputCtx, false, headerOutOpts)
	if err != nil {
		if useHW {
			return true, devName, false, utils.AnnotateHardwareErrorForScope(scope, true, err)
		}
		return false, "", false, err
	}
	defer outputCtx.CloseOutput()

	usedHWDecode := false
	usedHWEncode := false
	if vc := inputCtx.FindCodecContext(astiav.MediaTypeVideo); vc != nil {
		usedHWDecode = vc.UseHardware()
		if scope != nil && vc.CodecContext() != nil {
			scope.BindPointer(vc.CodecContext().UnsafePointer())
		}
	}
	if vc := outputCtx.FindCodecContext(astiav.MediaTypeVideo); vc != nil {
		usedHWEncode = vc.UseHardware()
	}

	if useHW {
		if !usedHWDecode && !usedHWEncode {
			// 双侧静默回退软件：立即退出当前函数，由 defer 严格按序关闭上下文并释放 GPU 租约/hwSem，
			// 再由上层申请 swSem 进行软件转码。
			return false, "", true, nil
		}
		if usedHWDecode != usedHWEncode {
			// 单侧硬件命中：通过 Resize 释放未命中的 decode_slots 或 encode_slots。
			if resizeErr := hwLease.Resize(ctx, usedHWDecode, usedHWEncode); resizeErr != nil {
				log.Printf("media: resize single-side hardware lease failed: %v", resizeErr)
			}
		}
	}

	setHeaderMeta(useHW && (usedHWDecode || usedHWEncode), devName)

	rotationAngle := 0.0
	if r, rErr := inputCtx.Rotation(); rErr == nil {
		rotationAngle = r
	}

	hwType := astiav.HardwareDeviceTypeNone
	if hwCtx != nil && (usedHWDecode || usedHWEncode) {
		hwType = hwCtx.Type()
	}

	fps := int(req.GetFps())
	frameHandlers := buildFrameHandlerContexts(inputCtx, hwType, rotationAngle, fps, req.GetWidth(), req.GetHeight())
	defer func() {
		for _, h := range frameHandlers {
			h.Free()
		}
	}()

	tc := transcoder.TranscodeContext{
		InStreamContext:      inputCtx,
		OutStreamContext:     outputCtx,
		Fps:                  fps,
		GopSize:              fps,
		BitRate:              req.GetBitRate(),
		Qmin:                 10,
		Qmax:                 35,
		MaxBFrames:           2,
		FrameHandlerContexts: frameHandlers,
		OOMScope:             scope,
		VideoEncoderOptions:  buildVideoEncoderOptions(fps, hwType),
	}

	if err := tc.Transcoding(hwCtx, int(req.GetStartTimeSeconds()), int(req.GetDurationSeconds())); err != nil {
		if useHW {
			return true, devName, false, utils.AnnotateHardwareErrorForScope(scope, true, err)
		}
		return false, "", false, err
	}
	return useHW, devName, false, nil
}

var (
	localHWProbeOnce   sync.Once
	localHWDeviceType  astiav.HardwareDeviceType
	localHWDeviceAvail bool
)

func probePreferredLocalHardwareType() (astiav.HardwareDeviceType, bool) {
	localHWProbeOnce.Do(func() {
		for _, hwType := range utils.GetSupportedHardwareDeviceTypes() {
			hwCtx := &wrapper.HardwareDeviceContext{}
			if err := hwCtx.CreateWithDevice(hwType, ""); err != nil {
				log.Printf("media: hardware device %v unavailable: %v", hwType, err)
				continue
			}
			hwCtx.Free()
			localHWDeviceType = hwType
			localHWDeviceAvail = true
			return
		}
	})
	return localHWDeviceType, localHWDeviceAvail
}

func createHardwareContextForLease(lease *HardwareLeaseHandle) (*wrapper.HardwareDeviceContext, error) {
	if devType, devStr := lease.DeviceBinding(); devType != astiav.HardwareDeviceTypeNone {
		hwCtx := &wrapper.HardwareDeviceContext{}
		if err := hwCtx.CreateWithDevice(devType, devStr); err != nil {
			return nil, err
		}
		return hwCtx, nil
	}
	hwType, ok := probePreferredLocalHardwareType()
	if !ok {
		return nil, nil
	}
	hwCtx := &wrapper.HardwareDeviceContext{}
	if err := hwCtx.CreateWithDevice(hwType, ""); err != nil {
		log.Printf("media: hardware device %v unavailable: %v", hwType, err)
		return nil, nil
	}
	return hwCtx, nil
}

func buildVideoEncoderOptions(fps int, hwType astiav.HardwareDeviceType) map[string]string {
	options := map[string]string{}
	switch hwType {
	case astiav.HardwareDeviceTypeCUDA:
		if fps > 0 {
			options["preset"] = "2"
			options["level"] = "62"
		} else {
			options["preset"] = "18"
			options["level"] = "62"
			options["profile"] = "2"
			options["rc"] = "8388609"
		}
	case astiav.HardwareDeviceTypeQSV:
		if fps > 0 {
			options["preset"] = "medium"
			options["profile"] = "main"
		} else {
			options["preset"] = "slower"
			options["profile"] = "high"
		}
		options["global_motion"] = "0"
		options["global_quality"] = "20"
		options["vsync"] = "cfr"
	default:
		options["max_slice_size"] = "13000"
		options["max_frame_size"] = "204800"
		options["crf"] = "5"
	}
	return options
}

func buildFrameHandlerContexts(inputCtx *wrapper.StreamContext, hwType astiav.HardwareDeviceType, rotationAngle float64, fps int, w, h string) map[astiav.MediaType]transcoder.FrameHandlerContext {
	handlers := make(map[astiav.MediaType]transcoder.FrameHandlerContext)
	if audioResampler := transcoder.NewResamplerAudioContext(); audioResampler != nil {
		handlers[astiav.MediaTypeAudio] = audioResampler
	}
	if inputCtx.FindCodecContext(astiav.MediaTypeVideo) != nil {
		filterContent := buildVideoFilterContent(hwType, rotationAngle, fps, w, h)
		if filterContent != "" {
			if vf := transcoder.NewVideoFilter(filterContent); vf != nil {
				handlers[astiav.MediaTypeVideo] = vf
			}
		}
	}
	return handlers
}

func isQuarterTurnRotation(rotationAngle float64) bool {
	deg := utils.NormalizeRotationDegrees(rotationAngle)
	return deg == 90 || deg == 270
}

func normalizeScaleDim(dim string) string {
	if strings.TrimSpace(dim) == "-1" {
		return "-2"
	}
	return dim
}

func buildVideoFilterContent(hwType astiav.HardwareDeviceType, rotationAngle float64, fps int, w, h string) string {
	filterName := utils.GetHardwareFilterName(hwType)
	var filterContent string

	if rotationAngle != 0 {
		angleFilterContent := utils.GetRotationFilterContent(rotationAngle)
		if angleFilterContent != "" {
			if filterName == "vpp_qsv" {
				filterContent = fmt.Sprintf("%s=%s", filterName, angleFilterContent)
			} else {
				filterContent = angleFilterContent
			}
		}
	}

	if filterName == "vpp_qsv" {
		if w != "" && h != "" {
			if isQuarterTurnRotation(rotationAngle) {
				w, h = h, w
			}
			if filterContent != "" {
				filterContent = fmt.Sprintf("%s:framerate=%d/1:w=%s:h=%s;", filterContent, fps, w, h)
			} else {
				filterContent = fmt.Sprintf("vpp_qsv=w=%s:h=%s:framerate=%d/1;", w, h, fps)
			}
		} else if filterContent != "" {
			filterContent = fmt.Sprintf("%s:framerate=%d/1;", filterContent, fps)
		} else {
			filterContent = fmt.Sprintf("vpp_qsv=framerate=%d/1;", fps)
		}
	} else if hwType != astiav.HardwareDeviceTypeNone {
		fpsStr := ""
		if fps > 0 {
			fpsStr = fmt.Sprintf("fps=fps=%d,", fps)
		}
		if isQuarterTurnRotation(rotationAngle) {
			w, h = h, w
		}
		if w != "" && h != "" {
			sw, sh := normalizeScaleDim(w), normalizeScaleDim(h)
			if filterContent != "" {
				filterContent = fmt.Sprintf("%sscale=w=%s:h=%s,format=nv12,%s;", fpsStr, sw, sh, filterContent)
			} else {
				filterContent = fmt.Sprintf("%sscale=w=%s:h=%s,format=nv12;", fpsStr, sw, sh)
			}
		} else if filterContent != "" {
			filterContent = fmt.Sprintf("%sformat=nv12,%s;", fpsStr, filterContent)
		} else {
			filterContent = fmt.Sprintf("%sformat=nv12;", fpsStr)
		}
	} else {
		fpsStr := ""
		if fps > 0 {
			fpsStr = fmt.Sprintf("fps=%d:round=near,", fps)
		}
		if isQuarterTurnRotation(rotationAngle) {
			w, h = h, w
		}
		if w != "" && h != "" {
			sw, sh := normalizeScaleDim(w), normalizeScaleDim(h)
			if filterContent != "" {
				filterContent = fmt.Sprintf("%sscale=%s:%s,%s;", fpsStr, sw, sh, filterContent)
			} else {
				filterContent = fmt.Sprintf("%sscale=%s:%s;", fpsStr, sw, sh)
			}
		} else if filterContent != "" {
			filterContent = fmt.Sprintf("%s%s;", fpsStr, filterContent)
		} else if fpsStr != "" {
			filterContent = fmt.Sprintf("fps=%d:round=near;", fps)
		}
	}
	return filterContent
}

// rotateImageIfNeeded 在纯 Go 内存中将视频帧按 displayMatrix 旋转为正向图像（无 libvips 依赖）。
// 与转码滤镜统一使用 ±1° 容差归一化角度，并正确处理非 (0,0) 原点的输入图像。
func rotateImageIfNeeded(src image.Image, angle float64) image.Image {
	deg := utils.NormalizeRotationDegrees(angle)
	if deg == 0 {
		return src
	}

	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	nrgba, ok := src.(*image.NRGBA)
	if !ok {
		nrgba = image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				nrgba.Set(x, y, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
	}
	nb := nrgba.Bounds()

	switch deg {
	case 90:
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				srcOff := nrgba.PixOffset(nb.Min.X+x, nb.Min.Y+y)
				dstOff := dst.PixOffset(h-1-y, x)
				copy(dst.Pix[dstOff:dstOff+4], nrgba.Pix[srcOff:srcOff+4])
			}
		}
		return dst
	case 180:
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				srcOff := nrgba.PixOffset(nb.Min.X+x, nb.Min.Y+y)
				dstOff := dst.PixOffset(w-1-x, h-1-y)
				copy(dst.Pix[dstOff:dstOff+4], nrgba.Pix[srcOff:srcOff+4])
			}
		}
		return dst
	case 270:
		dst := image.NewNRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				srcOff := nrgba.PixOffset(nb.Min.X+x, nb.Min.Y+y)
				dstOff := dst.PixOffset(y, w-1-x)
				copy(dst.Pix[dstOff:dstOff+4], nrgba.Pix[srcOff:srcOff+4])
			}
		}
		return dst
	default:
		return src
	}
}
