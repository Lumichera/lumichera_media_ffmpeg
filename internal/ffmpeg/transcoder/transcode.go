// Package transcoder 提供音视频转码功能
// 主要负责处理音视频文件的格式转换、压缩和编码
package transcoder

import (
	"errors"
	"fmt"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
)

// 错误定义
var (
	ErrUnsupportedMediaType = errors.New("不支持的媒体类型")
	ErrContinueProcessing   = errors.New("继续处理下一帧")
)

// FrameHandlerContext 帧处理器接口
// 用于自定义帧处理逻辑，比如滤镜、重采样等
type FrameHandlerContext interface {
	// OnStart 开始处理帧时调用，用于初始化
	OnStart(*astiav.Frame, *wrapper.HardwareDeviceContext, *wrapper.StreamContext, *wrapper.StreamContext, *wrapper.CodecWraper, *wrapper.CodecWraper) (*astiav.Frame, error)

	// OnHandle 处理每一帧，返回处理后的帧和时间基
	OnHandle(*astiav.Frame, *wrapper.CodecWraper, *wrapper.CodecWraper) (*astiav.Frame, *astiav.Rational, error)

	// OnEnd 处理结束时调用，用于清理工作
	OnEnd() error

	// Free 释放资源
	Free()
}

// TranscodeContext 转码上下文
// 包含转码过程中需要的所有配置和状态信息
type TranscodeContext struct {
	// === 编码参数配置 ===
	Fps        int   // 输出帧率
	GopSize    int   // GOP大小（关键帧间隔）
	MaxBFrames int   // 最大B帧数量
	BitRate    int64 // 比特率
	Qmin       int   // 质量最小值
	Qmax       int   // 质量最大值

	// === 流上下文 ===
	InStreamContext  *wrapper.StreamContext // 输入流上下文
	OutStreamContext *wrapper.StreamContext // 输出流上下文

	// === 编码器选项 ===
	VideoEncoderOptions map[string]string // 视频编码器选项
	AudioEncoderOptions map[string]string // 音频编码器选项

	// === 帧处理器 ===
	FrameHandlerContexts map[astiav.MediaType]FrameHandlerContext // 自定义帧处理器映射

	// === 硬件 OOM 归因作用域 ===
	OOMScope *utils.OOMScope

	// === 内部状态 ===
	bufferVideoTime     int64         // 缓冲区视频时间
	bufferTransferFrame *astiav.Frame // 缓冲区传输帧

	// 复用软件像素格式转换上下文，避免每帧重复创建和销毁 SwsContext。
	swsCtx    *astiav.SoftwareScaleContext
	swsWidth  int
	swsHeight int
	swsInFmt  astiav.PixelFormat
	swsOutFmt astiav.PixelFormat

	// === 寻址相关 ===
	seekEnd map[int]bool // 各流寻址结束标记

	// === 编码状态 ===
	videoStartEncode bool // 视频开始编码标记
	hasLastVideoPts  bool
	lastVideoPts     int64
}

func (t *TranscodeContext) annotateHWError(useHardware bool, err error) error {
	if !useHardware {
		return err
	}
	if t.OOMScope != nil {
		return utils.AnnotateHardwareErrorForScope(t.OOMScope, true, err)
	}
	return utils.AnnotateHardwareError(err)
}

// ====================================================================
// 编码器初始化方法
// ====================================================================

// initEncoder 根据媒体类型初始化对应的编码器
// 这是编码器初始化的入口方法
func (t *TranscodeContext) initEncoder(frame *astiav.Frame, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper, outputContext *wrapper.StreamContext, hardwareDeviceContext *wrapper.HardwareDeviceContext) error {
	// 如果输出流编码器上下文还未创建
	if outStream.CodecContext() == nil {
		switch inStream.MediaType() {
		case astiav.MediaTypeVideo:
			return t.initVideoEncoder(frame, inStream, outStream, outputContext, hardwareDeviceContext)
		case astiav.MediaTypeAudio:
			return t.initAudioEncoder(frame, inStream, outStream, outputContext, hardwareDeviceContext)
		default:
			return fmt.Errorf("不支持的媒体类型: %v", inStream.MediaType())
		}
	}
	return nil
}

// initVideoEncoder 初始化视频编码器
// 根据输入帧的属性配置视频编码器参数
func (t *TranscodeContext) initVideoEncoder(frame *astiav.Frame, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper, outputContext *wrapper.StreamContext, hardwareDeviceContext *wrapper.HardwareDeviceContext) error {
	// 获取硬件帧上下文（如果使用硬件加速）
	hardwareFramesContext := frame.HardwareFramesContext()

	if t.BitRate <= 0 {
		t.BitRate = max(inStream.CodecContext().BitRate(), 4000000)
	}
	if t.GopSize <= 0 {
		t.GopSize = inStream.CodecContext().GopSize()
	}

	// 配置视频编码器参数
	encoderParams := &wrapper.VideoCodecContextParams{
		Fps:         t.Fps,                   // 帧率
		BitRate:     t.BitRate,               // 比特率
		MaxBFrames:  t.MaxBFrames,            // 最大B帧数
		GopSize:     t.GopSize,               // GOP大小
		UseHardware: outStream.UseHardware(), // 是否使用硬件编码
		Width:       frame.Width(),           // 视频宽度
		Height:      frame.Height(),          // 视频高度
		PixelFormat: astiav.PixelFormatNone,  // 像素格式（自动选择）
		Qmin:        t.Qmin,                  // 质量最小值
		Qmax:        t.Qmax,                  // 质量最大值

		// 硬件相关
		HardwareDeviceContext: hardwareDeviceContext,
		HardwareFramesContext: hardwareFramesContext,

		// 流相关
		OutputStream:        outStream.Stream(),
		DecoderCodecContext: inStream.CodecContext(),
		EncoderOptions:      t.VideoEncoderOptions,
	}

	// 如果输出格式需要全局头部
	if outputContext.HasOutputFormatFlag(astiav.IOFormatFlagGlobalheader) {
		encoderParams.EncoderFlags = []astiav.CodecContextFlag{
			astiav.CodecContextFlagGlobalHeader,
		}
	}

	// 创建编码器上下文
	if err := outStream.NewContext(encoderParams); err != nil {
		return fmt.Errorf("视频编码器初始化失败: %w", err)
	}
	if t.OOMScope != nil && outStream.UseHardware() && outStream.CodecContext() != nil {
		t.OOMScope.BindPointer(outStream.CodecContext().UnsafePointer())
	}

	return nil
}

// forceInitMissingEncoders 为在当前片段中尚未产生帧的流使用输入流参数补齐编码器初始化，
// 避免输出封装头永远等待缺失流而阻塞或丢弃已缓存包。
func (t *TranscodeContext) forceInitMissingEncoders(hardwareDeviceContext *wrapper.HardwareDeviceContext) error {
	for _, inStream := range t.InStreamContext.Iterator() {
		outStream := t.OutStreamContext.FindCodecContext(inStream.MediaType())
		if outStream == nil || outStream.CodecContext() != nil {
			continue
		}
		decCtx := inStream.CodecContext()
		if decCtx == nil {
			continue
		}
		switch inStream.MediaType() {
		case astiav.MediaTypeAudio:
			chLayout := decCtx.ChannelLayout()
			sampleRate := decCtx.SampleRate()
			if sampleRate <= 0 {
				sampleRate = 48000
			}
			params := &wrapper.AudioCodecContextParams{
				ChannelLayout:       &chLayout,
				SampleRate:          sampleRate,
				BitRate:             sampleRate * max(chLayout.Channels(), 1) * 2,
				OutputStream:        outStream.Stream(),
				DecoderCodecContext: decCtx,
				EncoderOptions:      t.AudioEncoderOptions,
			}
			if t.OutStreamContext.HasOutputFormatFlag(astiav.IOFormatFlagGlobalheader) {
				params.EncoderFlags = []astiav.CodecContextFlag{astiav.CodecContextFlagGlobalHeader}
			}
			if err := outStream.NewContext(params); err != nil {
				return fmt.Errorf("补齐音频编码器初始化失败: %w", err)
			}
		case astiav.MediaTypeVideo:
			w, h := decCtx.Width(), decCtx.Height()
			if w <= 0 || h <= 0 {
				continue
			}
			bitRate := t.BitRate
			if bitRate <= 0 {
				bitRate = max(decCtx.BitRate(), 4000000)
			}
			gopSize := t.GopSize
			if gopSize <= 0 {
				gopSize = decCtx.GopSize()
			}
			params := &wrapper.VideoCodecContextParams{
				Fps:                   t.Fps,
				BitRate:               bitRate,
				MaxBFrames:            t.MaxBFrames,
				GopSize:               gopSize,
				UseHardware:           outStream.UseHardware() && hardwareDeviceContext != nil,
				Width:                 w,
				Height:                h,
				PixelFormat:           astiav.PixelFormatNone,
				Qmin:                  t.Qmin,
				Qmax:                  t.Qmax,
				HardwareDeviceContext: hardwareDeviceContext,
				OutputStream:          outStream.Stream(),
				DecoderCodecContext:   decCtx,
				EncoderOptions:        t.VideoEncoderOptions,
			}
			if t.OutStreamContext.HasOutputFormatFlag(astiav.IOFormatFlagGlobalheader) {
				params.EncoderFlags = []astiav.CodecContextFlag{astiav.CodecContextFlagGlobalHeader}
			}
			if err := outStream.NewContext(params); err != nil {
				return fmt.Errorf("补齐视频编码器初始化失败: %w", err)
			}
			if t.OOMScope != nil && outStream.UseHardware() && outStream.CodecContext() != nil {
				t.OOMScope.BindPointer(outStream.CodecContext().UnsafePointer())
			}
		}
	}
	return nil
}

// initAudioEncoder 初始化音频编码器
// 根据输入帧的属性配置音频编码器参数
func (t *TranscodeContext) initAudioEncoder(frame *astiav.Frame, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper, outputContext *wrapper.StreamContext, hardwareDeviceContext *wrapper.HardwareDeviceContext) error {
	// 获取音频通道布局
	channelLayout := frame.ChannelLayout()

	// 配置音频编码器参数
	encoderParams := &wrapper.AudioCodecContextParams{
		ChannelLayout: &channelLayout,                                    // 通道布局
		SampleRate:    frame.SampleRate(),                                // 采样率
		BitRate:       frame.SampleRate() * channelLayout.Channels() * 2, // 比特率计算

		// 流相关
		OutputStream:        outStream.Stream(),
		DecoderCodecContext: inStream.CodecContext(),
		EncoderOptions:      t.AudioEncoderOptions,
	}

	// 如果输出格式需要全局头部
	if outputContext.HasOutputFormatFlag(astiav.IOFormatFlagGlobalheader) {
		encoderParams.EncoderFlags = []astiav.CodecContextFlag{
			astiav.CodecContextFlagGlobalHeader,
		}
	}

	// 创建编码器上下文
	if err := outStream.NewContext(encoderParams); err != nil {
		return fmt.Errorf("音频编码器初始化失败: %w", err)
	}

	return nil
}

// ====================================================================
// 帧处理和格式转换方法
// ====================================================================

// newBufferTransferFrame 创建缓冲区传输帧
// 用于在不同像素格式间转换或硬件/软件之间传输
func (t *TranscodeContext) newBufferTransferFrame(outStream *wrapper.CodecWraper, outPixelFormat astiav.PixelFormat) *astiav.Frame {
	bufferTransferFrame := astiav.AllocFrame()

	// 检查是否有硬件帧上下文
	hfc := outStream.CodecContext().HardwareFramesContext()
	if hfc != nil {
		// 使用硬件像素格式
		bufferTransferFrame.SetPixelFormat(hfc.HardwarePixelFormat())
		bufferTransferFrame.AllocHardwareBuffer(hfc)
	} else {
		// 使用软件像素格式
		bufferTransferFrame.SetPixelFormat(outPixelFormat)
	}
	return bufferTransferFrame
}

// toHardwareFrame 将帧转换为目标格式
// 处理硬件/软件间的像素格式转换和数据传输
func (t *TranscodeContext) toHardwareFrame(srcFrame *astiav.Frame, outStream *wrapper.CodecWraper) (*astiav.Frame, error) {
	inPixelFormat := srcFrame.PixelFormat()
	outPixelFormat := outStream.CodecContext().PixelFormat()

	// 如果像素格式相同，直接返回原帧
	if inPixelFormat == outPixelFormat {
		return srcFrame, nil
	}

	// 获取缓冲区传输帧
	bufferTransferFrame := t.newBufferTransferFrame(outStream, outPixelFormat)
	unRefBufferTransferFrame := func() {
		bufferTransferFrame.Unref()
		bufferTransferFrame.Free()
	}
	// 判断是否涉及硬件加速
	inIsHardware := inPixelFormat.Descriptor().Flags().Has(astiav.PixelFormatDescriptorFlagHwAccel)
	outIsHardware := outPixelFormat.Descriptor().Flags().Has(astiav.PixelFormatDescriptorFlagHwAccel)

	if inIsHardware || outIsHardware {
		// 硬件加速数据传输
		if err := srcFrame.TransferHardwareData(bufferTransferFrame); err != nil {
			unRefBufferTransferFrame()
			return nil, fmt.Errorf("硬件帧数据传输失败: %w (输入格式: %v, 输出格式: %v)",
				t.annotateHWError(true, err), srcFrame.PixelFormat(), bufferTransferFrame.PixelFormat())
		}
	} else {
		// 复用软件缩放/像素格式转换上下文，仅在尺寸或像素格式变化时重建。
		w, h := srcFrame.Width(), srcFrame.Height()
		if t.swsCtx == nil || t.swsWidth != w || t.swsHeight != h || t.swsInFmt != inPixelFormat || t.swsOutFmt != outPixelFormat {
			if t.swsCtx != nil {
				t.swsCtx.Free()
				t.swsCtx = nil
			}
			scaleContext, err := astiav.CreateSoftwareScaleContext(
				w, h, inPixelFormat,
				w, h, outPixelFormat,
				astiav.SoftwareScaleContextFlags(astiav.SoftwareScaleContextFlagBilinear),
			)
			if err != nil {
				unRefBufferTransferFrame()
				return nil, fmt.Errorf("创建软件缩放上下文失败: %w", err)
			}
			t.swsCtx = scaleContext
			t.swsWidth = w
			t.swsHeight = h
			t.swsInFmt = inPixelFormat
			t.swsOutFmt = outPixelFormat
		}

		if err := t.swsCtx.ScaleFrame(srcFrame, bufferTransferFrame); err != nil {
			unRefBufferTransferFrame()
			return nil, fmt.Errorf("帧缩放失败: %w", err)
		}
	}

	// 保持时间戳
	bufferTransferFrame.SetPts(srcFrame.Pts())
	return bufferTransferFrame, nil
}

// ====================================================================
// 编码方法
// ====================================================================

// encode 编码帧并写入输出流
// 这是编码过程的核心方法
func (t *TranscodeContext) encode(srcFrame *astiav.Frame, pkt *astiav.Packet, inStream, outStream *wrapper.CodecWraper) error {
	var err error
	var frame *astiav.Frame

	if outStream == nil || outStream.CodecContext() == nil {
		return fmt.Errorf("输出编码器未初始化: %v", outStream.MediaType())
	}

	// 如果有输入帧需要处理
	if srcFrame != nil {
		// 对于视频帧，需要进行格式转换和单调 PTS 校验
		if outStream.MediaType() == astiav.MediaTypeVideo {
			// 硬件解码器（如 vp9_cuvid）或低精度容器时间基换算后可能产生重复/倒退的帧 PTS，
			// 若直接送入带 B 帧的编码器（如 h264_nvenc），会产生重复 DTS 导致 muxer 报 EINVAL。
			// 丢弃 PTS 未严格递增的重复视频帧，既保证 DTS 单调又避免视频时间轴漂移。
			if pts := srcFrame.Pts(); pts != astiav.NoPtsValue {
				if t.hasLastVideoPts && pts <= t.lastVideoPts {
					return nil
				}
				t.lastVideoPts = pts
				t.hasLastVideoPts = true
			}
			if frame, err = t.toHardwareFrame(srcFrame, outStream); err != nil {
				return fmt.Errorf("帧格式转换失败: %w", err)
			}
			// 重置图片类型，让编码器自动决定
			frame.SetPictureType(astiav.PictureTypeNone)
			if frame != srcFrame {
				defer func() {
					frame.Unref()
					frame.Free()
				}()
			}
		} else {
			frame = srcFrame
		}
	}

	// 发送帧到编码器（frame 为 nil 时等价于 flush）
	if err = outStream.CodecContext().SendFrame(frame); err != nil {
		if outStream.UseHardware() {
			return fmt.Errorf("发送帧到编码器失败: %w", t.annotateHWError(true, err))
		}
		return fmt.Errorf("发送帧到编码器失败: %w", err)
	}

	// 使用独立的输出包对象，避免与解码共用同一个 pkt
	outPkt := astiav.AllocPacket()
	defer outPkt.Free()

	for {
		if err = outStream.CodecContext().ReceivePacket(outPkt); err != nil {
			if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
				// 编码器暂时没有数据或已结束，属正常情况
				return nil
			}
			return fmt.Errorf("从编码器接收数据包失败: %w", err)
		}
		// 使用真实的输出流索引，而不是媒体类型值
		outPkt.SetStreamIndex(outStream.Stream().Index())

		// 某些音频编码器（尤其在重采样/直通混合路径下）返回的 packet duration 可能为空，
		// 若交给封装层的通用兜底逻辑，音频时长会被错误地按视频规则估算，导致时间轴异常。
		if frame != nil && outStream.MediaType() == astiav.MediaTypeAudio &&
			(outPkt.Duration() <= 0 || outPkt.Duration() == astiav.NoPtsValue) &&
			frame.SampleRate() > 0 && frame.NbSamples() > 0 {
			duration := astiav.RescaleQ(
				int64(frame.NbSamples()),
				astiav.NewRational(1, frame.SampleRate()),
				outStream.CodecContext().TimeBase(),
			)
			if duration > 0 {
				outPkt.SetDuration(duration)
			}
		}

		if err = t.OutStreamContext.WriteInterleavedFrame(outPkt); err != nil {
			return fmt.Errorf("写入交错帧失败: %w", err)
		}

		outPkt.Unref()
	}
}

// ====================================================================
// 时间控制和定位方法
// ====================================================================

// checkSeekEnd 检查是否到达指定的结束时间
// 处理音视频同步和时间范围控制
func (t *TranscodeContext) checkSeekEnd(frame *astiav.Frame, outStream *wrapper.CodecWraper, seekTime, seekDuration int) error {
	// 将PTS转换为秒
	seconds := astiav.Pts2Seconds(frame.Pts(), outStream.CodecContext().TimeBase())

	// 音视频统一按目标起点裁剪，避免 seek 回退到前置关键帧时把起点之前的帧编入输出。
	if seekTime > 0 && seconds < float64(seekTime) {
		return ErrContinueProcessing
	}

	// 以 AV_TIME_BASE（微秒）为单位记录起止时间，与 StreamContext.outputDuration 和 AVFormatContext.duration 保持一致。
	timeUs := astiav.RescaleQ(frame.Pts(), outStream.CodecContext().TimeBase(), astiav.NewRational(1, astiav.TimeBase))
	outStream.SetFirstTime(timeUs)

	if seekDuration > 0 {
		endTime := float64(seekDuration)
		if seekTime > 0 {
			endTime += float64(seekTime)
		}
		if seconds >= endTime {
			return wrapper.ErrorSeekEnd
		}
	}

	outStream.SetLastTime(timeUs)

	return nil
}

// ====================================================================
// 帧处理器编码方法
// ====================================================================

// encodeFromHandler 使用自定义帧处理器进行编码（frame == nil 表示冲刷处理器缓冲）
// 适用于需要滤镜、重采样等特殊处理的场景
func (t *TranscodeContext) encodeFromHandler(frameHandlerContext FrameHandlerContext, frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper, seekTime, seekDuration int) error {

	inputContext := t.InStreamContext
	outputContext := t.OutStreamContext

	// 8. 结束处理
	defer frameHandlerContext.OnEnd()

	// 1. 音频编码器优先在 OnStart 前初始化，这样重采样器首帧即可拿到真实的编码器 frame_size、采样格式与时间基。
	if frame != nil && outStream.CodecContext() == nil && inStream.MediaType() == astiav.MediaTypeAudio {
		if err := t.initAudioEncoder(frame, inStream, outStream, outputContext, hardwareDeviceContext); err != nil {
			return fmt.Errorf("音频编码器初始化失败: %w", err)
		}
	}

	var err error
	var bufferFrame *astiav.Frame

	// 2. 初始化或向帧处理器输入当前帧（frame == nil 表示冲刷）
	if bufferFrame, err = frameHandlerContext.OnStart(frame, hardwareDeviceContext, inputContext, outputContext, inStream, outStream); err != nil {
		if hardwareDeviceContext != nil && (inStream.UseHardware() || outStream.UseHardware()) {
			return fmt.Errorf("帧处理器初始化失败: %w", t.annotateHWError(true, err))
		}
		return fmt.Errorf("帧处理器初始化失败: %w", err)
	}
	if bufferFrame == nil {
		return nil
	}

	isSeekEnd := false
	// 3. 处理所有输出帧
	for {
		var filterTimeBase *astiav.Rational

		// 处理帧并获取输出
		if bufferFrame, filterTimeBase, err = frameHandlerContext.OnHandle(bufferFrame, inStream, outStream); err != nil {
			return fmt.Errorf("帧处理失败: %w", err)
		}

		// 如果没有输出帧，处理结束
		if bufferFrame == nil {
			if isSeekEnd {
				return wrapper.ErrorSeekEnd
			}
			break
		}

		if isSeekEnd {
			continue
		}

		// 4. 如果是视频流且编码器未初始化，则初始化视频编码器
		if outStream.CodecContext() == nil && inStream.MediaType() == astiav.MediaTypeVideo {
			if err = t.initVideoEncoder(bufferFrame, inStream, outStream, outputContext, hardwareDeviceContext); err != nil {
				return fmt.Errorf("视频编码器初始化失败: %w", err)
			}
		}

		// 5. 调整时间基（如果滤镜/重采样器时间基与编码器不同）
		if filterTimeBase != nil && !filterTimeBase.Equal(outStream.CodecContext().TimeBase()) {
			bufferFrame.SetPts(astiav.RescaleQ(bufferFrame.Pts(), *filterTimeBase, outStream.CodecContext().TimeBase()))
		}

		// 6. 检查时间范围
		if err := t.checkSeekEnd(bufferFrame, outStream, seekTime, seekDuration); err != nil {
			if errors.Is(err, ErrContinueProcessing) {
				continue
			}
			isSeekEnd = true
			continue
		}

		// 7. 编码并写入
		if err := t.encode(bufferFrame, pkt, inStream, outStream); err != nil {
			return err
		}

	}

	return nil
}

// encodeFromSelf 直接编码（不使用帧处理器）
// 适用于简单的转码场景，只进行基本的编码处理
func (t *TranscodeContext) encodeFromSelf(frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper, seekTime, seekDuration int) error {
	outputContext := t.OutStreamContext

	// 1. 初始化编码器
	if err := t.initEncoder(frame, inStream, outStream, outputContext, hardwareDeviceContext); err != nil {
		return err
	}

	// 2. 确定要使用的PTS（时间戳）
	var ptsToUse int64
	if frame.Pts() != astiav.NoPtsValue {
		// 优先使用帧的PTS
		ptsToUse = frame.Pts()
	} else {
		// 如果PTS无效，使用最佳估计时间戳
		ptsToUse = frame.BestEffortTimestamp()
	}

	// 如果仍然没有有效的时间戳，跳过这一帧
	if ptsToUse == astiav.NoPtsValue {
		return nil
	}

	// 3. 转换时间基：从输入流时间基转换为输出流时间基
	frame.SetPts(astiav.RescaleQ(ptsToUse, inStream.CodecContext().TimeBase(), outStream.CodecContext().TimeBase()))

	// 4. 检查时间范围
	if err := t.checkSeekEnd(frame, outStream, seekTime, seekDuration); err != nil {
		if errors.Is(err, ErrContinueProcessing) {
			return nil
		}
		return err
	}

	// 5. 编码并写入
	return t.encode(frame, pkt, inStream, outStream)
}

// ====================================================================
// 解码到编码的主处理方法
// ====================================================================

func (t *TranscodeContext) allotDecToEnc(inStreamIndex int, inStream *wrapper.CodecWraper, frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, outStream *wrapper.CodecWraper, seekTime, seekDuration int) error {
	// 8. 选择处理方式：优先使用自定义帧处理器
	if len(t.FrameHandlerContexts) > 0 {
		frameHandlerContext, ok := t.FrameHandlerContexts[inStream.MediaType()]

		if ok && frameHandlerContext != nil {
			// 使用自定义帧处理器
			if err := t.encodeFromHandler(frameHandlerContext, frame, pkt, hardwareDeviceContext, inStream, outStream, seekTime, seekDuration); err != nil {
				if errors.Is(err, wrapper.ErrorSeekEnd) {
					t.seekEnd[inStreamIndex] = true
					return nil
				}
				return err
			}
			return ErrContinueProcessing
		}
	}

	// 9. 使用直接编码方式
	if err := t.encodeFromSelf(frame, pkt, hardwareDeviceContext, inStream, outStream, seekTime, seekDuration); err != nil {
		if errors.Is(err, wrapper.ErrorSeekEnd) {
			t.seekEnd[inStreamIndex] = true
			return nil
		}
		return err
	}
	return ErrContinueProcessing
}

func (t *TranscodeContext) decToEncFromHandler(inStreamIndex int, inStream *wrapper.CodecWraper, frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, outStream *wrapper.CodecWraper, seekTime, seekDuration int) error {
	// 从解码器接收帧
	if err := inStream.CodecContext().ReceiveFrame(frame); err != nil {
		if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
			return nil
		}
		if hardwareDeviceContext != nil && inStream.UseHardware() {
			return fmt.Errorf("从解码器接收帧失败: %w", t.annotateHWError(true, err))
		}
		return fmt.Errorf("从解码器接收帧失败: %w", err)
	}

	// 确保帧在函数结束时被释放
	defer frame.Unref()

	return t.allotDecToEnc(inStreamIndex, inStream, frame, pkt, hardwareDeviceContext, outStream, seekTime, seekDuration)
}

// decToEnc 解码输入数据并编码输出
// 这是转码过程的核心循环，处理每个数据包的解码和编码
func (t *TranscodeContext) decToEnc(frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, seekTime, seekDuration int) error {
	inputContext := t.InStreamContext
	outputContext := t.OutStreamContext

	// 1. 从输入流读取数据包
	if err := inputContext.ReadFrame(pkt); err != nil {
		if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
			return err
		}
		return fmt.Errorf("读取输入帧失败: %w", err)
	}

	// 确保数据包在函数结束时被释放
	defer pkt.Unref()

	// 2. 检查当前流是否已经处理完成
	inStreamIndex := pkt.StreamIndex()
	if t.seekEnd[inStreamIndex] {
		// 检查是否所有流都已处理完成
		codecSize := inputContext.CodecsSize()
		if len(t.seekEnd) == codecSize {
			allEnd := true
			for _, end := range t.seekEnd {
				if !end {
					allEnd = false
					break
				}
			}
			if allEnd {
				return wrapper.ErrorSeekEnd
			}
		}
		return nil
	}

	// 3. 获取输入流编码器
	inStream, ok := inputContext.Codecs()[inStreamIndex]
	if !ok {
		return ErrUnsupportedMediaType
	}

	// 4. 获取对应的输出流编码器（按媒体类型查找）
	outStream := outputContext.FindCodecContext(inStream.MediaType())
	if outStream == nil {
		return fmt.Errorf("未找到输出流 (媒体类型: %v)", inStream.MediaType())
	}

	// 5. 调整数据包时间戳
	pkt.RescaleTs(inStream.Stream().TimeBase(), inStream.CodecContext().TimeBase())

	// 6. 发送数据包到解码器
	if err := inStream.CodecContext().SendPacket(pkt); err != nil {
		if hardwareDeviceContext != nil && inStream.UseHardware() {
			return fmt.Errorf("发送数据包到解码器失败: %w", t.annotateHWError(true, err))
		}
		return fmt.Errorf("发送数据包到解码器失败: %w", err)
	}

	// 7. 从解码器接收帧并处理
	for {
		err := t.decToEncFromHandler(inStreamIndex, inStream, frame, pkt, hardwareDeviceContext, outStream, seekTime, seekDuration)
		if errors.Is(err, ErrContinueProcessing) {
			continue
		}
		return err
	}
}

// flushDecoders 在输入到达 EOF 后向尚未结束的解码器发送 nil 包，取出内部缓冲的尾部帧。
func (t *TranscodeContext) flushDecoders(frame *astiav.Frame, pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, seekTime, seekDuration int) error {
	for inStreamIndex, inStream := range t.InStreamContext.Iterator() {
		if t.seekEnd[inStreamIndex] {
			continue
		}
		outStream := t.OutStreamContext.FindCodecContext(inStream.MediaType())
		if outStream == nil {
			continue
		}
		if err := inStream.CodecContext().SendPacket(nil); err != nil && !errors.Is(err, astiav.ErrEof) {
			if hardwareDeviceContext != nil && inStream.UseHardware() {
				return fmt.Errorf("冲刷解码器失败: %w", t.annotateHWError(true, err))
			}
			return fmt.Errorf("冲刷解码器失败: %w", err)
		}
		for {
			err := t.decToEncFromHandler(inStreamIndex, inStream, frame, pkt, hardwareDeviceContext, outStream, seekTime, seekDuration)
			if errors.Is(err, ErrContinueProcessing) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// flushFrameHandlers 冲刷视频滤镜和音频重采样器（SwrContext + AudioFifo）中的残留帧。
func (t *TranscodeContext) flushFrameHandlers(pkt *astiav.Packet, hardwareDeviceContext *wrapper.HardwareDeviceContext, seekTime, seekDuration int) error {
	if len(t.FrameHandlerContexts) == 0 {
		return nil
	}
	for _, inStream := range t.InStreamContext.Iterator() {
		handler, ok := t.FrameHandlerContexts[inStream.MediaType()]
		if !ok || handler == nil {
			continue
		}
		outStream := t.OutStreamContext.FindCodecContext(inStream.MediaType())
		if outStream == nil {
			continue
		}
		if err := t.encodeFromHandler(handler, nil, pkt, hardwareDeviceContext, inStream, outStream, seekTime, seekDuration); err != nil {
			if errors.Is(err, wrapper.ErrorSeekEnd) {
				continue
			}
			return err
		}
	}
	return nil
}

// flushEncoders 冲刷所有已初始化的编码器。
func (t *TranscodeContext) flushEncoders(pkt *astiav.Packet) error {
	for _, inStream := range t.InStreamContext.Iterator() {
		outStream := t.OutStreamContext.FindCodecContext(inStream.MediaType())
		if outStream == nil || outStream.CodecContext() == nil {
			continue
		}
		if err := t.encode(nil, pkt, inStream, outStream); err != nil {
			return err
		}
	}
	return nil
}

// ====================================================================
// 主转码方法
// ====================================================================

// Transcoding 执行主要的转码过程
// 这是转码器的入口方法，负责整个转码流程的协调
func (t *TranscodeContext) Transcoding(hardwareDeviceContext *wrapper.HardwareDeviceContext, seekTime int, seekDuration int) (err error) {
	// 1. 捕获 panic 并转换为命名返回值 err，绝不将中断的转码误当作成功返回。
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("transcode panic: %v", recovered)
		}
	}()

	// 2. 激活FFmpeg日志
	utils.ActiveLog()

	// 3. 设置资源清理
	defer func() {
		if t.bufferTransferFrame != nil {
			t.bufferTransferFrame.Unref()
			t.bufferTransferFrame.Free()
			t.bufferTransferFrame = nil
		}
		if t.swsCtx != nil {
			t.swsCtx.Free()
			t.swsCtx = nil
		}
	}()

	// 4. 分配工作内存
	frame := astiav.AllocFrame()
	defer frame.Free()

	pkt := astiav.AllocPacket()
	defer pkt.Free()

	// 注册缺失流编码器补齐回调，防止某条流无帧时封装头永远无法写入。
	t.OutStreamContext.SetForceInitEncoders(func() error {
		return t.forceInitMissingEncoders(hardwareDeviceContext)
	})

	// 5. 初始化寻址结束标记
	t.seekEnd = make(map[int]bool, t.OutStreamContext.CodecsSize())

	// 6. 主转码循环
	reachedEOF := false
	for {
		loopErr := t.decToEnc(frame, pkt, hardwareDeviceContext, seekTime, seekDuration)
		if loopErr == nil {
			continue
		}
		if errors.Is(loopErr, ErrUnsupportedMediaType) {
			continue
		}
		if errors.Is(loopErr, astiav.ErrEof) {
			reachedEOF = true
			break
		}
		if errors.Is(loopErr, wrapper.ErrorSeekEnd) {
			break
		}
		return loopErr
	}

	// 7. 按顺序冲刷：解码器（仅 EOF） -> 滤镜/重采样器 -> 编码器 -> 写入文件尾。
	if reachedEOF {
		if err = t.flushDecoders(frame, pkt, hardwareDeviceContext, seekTime, seekDuration); err != nil {
			return err
		}
	}
	if err = t.flushFrameHandlers(pkt, hardwareDeviceContext, seekTime, seekDuration); err != nil {
		return err
	}
	if err = t.flushEncoders(pkt); err != nil {
		return err
	}
	if err = t.OutStreamContext.WriteTrailer(); err != nil {
		return fmt.Errorf("写入文件尾部失败: %w", err)
	}
	return nil
}
