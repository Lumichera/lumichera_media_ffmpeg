package media

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gpuv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/gpu/v1"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type localFileCallbackProvider struct {
	client mediav1.MediaSourceClient
}

func (p *localFileCallbackProvider) MediaSourceClient() (mediav1.MediaSourceClient, func(), error) {
	return p.client, func() {}, nil
}

func (p *localFileCallbackProvider) HostGPUClient() (gpuv1.HostGPUClient, func(), error) {
	return nil, func() {}, status.Error(codes.Unavailable, "no host gpu in unit test")
}

type localFileSourceClient struct {
	mediav1.MediaSourceClient
	files map[string][]byte
}

func (c *localFileSourceClient) ReadAt(_ context.Context, req *mediav1.ReadAtRequest, _ ...grpc.CallOption) (*mediav1.ReadAtResponse, error) {
	data, ok := c.files[req.GetSourceHandle()]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "handle %q not found", req.GetSourceHandle())
	}
	off := int(req.GetOffset())
	if off >= len(data) {
		return &mediav1.ReadAtResponse{Eof: true, TotalSize: int64(len(data))}, nil
	}
	end := off + int(req.GetLength())
	if end > len(data) {
		end = len(data)
	}
	return &mediav1.ReadAtResponse{
		Data:      append([]byte(nil), data[off:end]...),
		Eof:       end >= len(data),
		TotalSize: int64(len(data)),
	}, nil
}

type captureTranscodeStream struct {
	grpc.ServerStream
	ctx    context.Context
	header *mediav1.TranscodeSegmentHeader
	footer *mediav1.TranscodeSegmentFooter
	data   bytes.Buffer
}

func (s *captureTranscodeStream) Context() context.Context   { return s.ctx }
func (s *captureTranscodeStream) SetHeader(metadata.MD) error  { return nil }
func (s *captureTranscodeStream) SendHeader(metadata.MD) error { return nil }
func (s *captureTranscodeStream) SetTrailer(metadata.MD)       {}
func (s *captureTranscodeStream) Send(chunk *mediav1.TranscodeSegmentChunk) error {
	switch p := chunk.GetPayload().(type) {
	case *mediav1.TranscodeSegmentChunk_Header:
		s.header = p.Header
	case *mediav1.TranscodeSegmentChunk_Data:
		s.data.Write(p.Data)
	case *mediav1.TranscodeSegmentChunk_Footer:
		s.footer = p.Footer
	}
	return nil
}

type captureExtractFrameStream struct {
	grpc.ServerStream
	ctx    context.Context
	header *mediav1.ExtractFrameHeader
	data   bytes.Buffer
}

func (s *captureExtractFrameStream) Context() context.Context   { return s.ctx }
func (s *captureExtractFrameStream) SetHeader(metadata.MD) error  { return nil }
func (s *captureExtractFrameStream) SendHeader(metadata.MD) error { return nil }
func (s *captureExtractFrameStream) SetTrailer(metadata.MD)       {}
func (s *captureExtractFrameStream) Send(chunk *mediav1.ExtractFrameChunk) error {
	switch p := chunk.GetPayload().(type) {
	case *mediav1.ExtractFrameChunk_Header:
		s.header = p.Header
	case *mediav1.ExtractFrameChunk_Data:
		s.data.Write(p.Data)
	}
	return nil
}

func findFFmpegTools(t *testing.T) (string, string) {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "dev", "n7.0.2", "bin"),
	}
	for _, dir := range candidates {
		ff := filepath.Join(dir, "ffmpeg.exe")
		fp := filepath.Join(dir, "ffprobe.exe")
		if _, err := os.Stat(ff); err == nil {
			if _, err := os.Stat(fp); err == nil {
				return ff, fp
			}
		}
	}
	ff, err1 := exec.LookPath("ffmpeg")
	fp, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg/ffprobe binary not found; skipping real FFmpeg integration test")
	}
	return ff, fp
}

func runFFmpeg(t *testing.T, ffmpegBin string, args ...string) {
	t.Helper()
	cmd := exec.Command(ffmpegBin, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, string(out))
	}
}

type ffprobeResult struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		NbFrames  string `json:"nb_frames"`
		Duration  string `json:"duration"`
	} `json:"streams"`
	Packets []struct {
		CodecType string `json:"codec_type"`
	} `json:"packets"`
}

func probeFilePackets(t *testing.T, ffprobeBin, path string) ffprobeResult {
	t.Helper()
	cmd := exec.Command(ffprobeBin,
		"-v", "error",
		"-show_streams",
		"-show_packets",
		"-of", "json",
		path,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s failed: %v\n%s", path, err, string(out))
	}
	var res ffprobeResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("parse ffprobe json failed: %v", err)
	}
	return res
}

func countPackets(res ffprobeResult) (videoPkts, audioPkts int) {
	for _, p := range res.Packets {
		switch p.CodecType {
		case "video":
			videoPkts++
		case "audio":
			audioPkts++
		}
	}
	return
}

func pickH264Encoder(t *testing.T, ffmpegBin string) string {
	t.Helper()
	cmd := exec.Command(ffmpegBin, "-hide_banner", "-encoders")
	out, err := cmd.CombinedOutput()
	if err == nil {
		s := string(out)
		for _, enc := range []string{"libopenh264", "libx264", "h264_nvenc"} {
			if strings.Contains(s, " "+enc+" ") {
				return enc
			}
		}
	}
	return "libopenh264"
}

func TestMediaServerTranscodeAndExtractRegressions(t *testing.T) {
	ffmpegBin, ffprobeBin := findFFmpegTools(t)
	h264Enc := pickH264Encoder(t, ffmpegBin)
	tmpDir := t.TempDir()

	// 1. 生成各类测试样本：
	// - webm (VP9 + Opus, 5s, 30fps) -> 覆盖 H1, H2, H3
	// - mp4 (H.264 + AAC, 4s, 30fps) -> 覆盖 H4 (AAC 首帧裁短/重分帧)
	// - audio_only.mka (纯 Opus, 3s) -> 覆盖 H5 (纯音频越界)
	// - multi_audio.mkv (H.264 + 2 音轨, 3s) -> 覆盖 H5 (多音轨空指针)
	// - short.mp4 (0.12s 短视频) -> 覆盖 H7 (截图冲刷解码器)
	// - short_audio.mkv (5s 视频 + 1s 音频) -> 覆盖 M1 (片段中缺失音频帧)
	webmPath := filepath.Join(tmpDir, "sample.webm")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-c:v", "libvpx-vp9", "-b:v", "200k", "-g", "30", "-deadline", "realtime", "-cpu-used", "8",
		"-c:a", "libopus", "-b:a", "64k",
		webmPath,
	)

	mp4Path := filepath.Join(tmpDir, "sample.mp4")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-c:v", h264Enc, "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-b:a", "96k",
		mp4Path,
	)

	mkaPath := filepath.Join(tmpDir, "audio_only.mka")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
		"-c:a", "libopus", "-b:a", "64k",
		mkaPath,
	)

	multiAudioPath := filepath.Join(tmpDir, "multi_audio.mkv")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=3",
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0",
		"-c:v", h264Enc, "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k",
		multiAudioPath,
	)

	shortPath := filepath.Join(tmpDir, "short.mp4")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=0.12",
		"-c:v", h264Enc, "-pix_fmt", "yuv420p",
		shortPath,
	)

	shortAudioPath := filepath.Join(tmpDir, "short_audio.mkv")
	runFFmpeg(t, ffmpegBin,
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
		"-c:v", h264Enc, "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-b:a", "64k",
		shortAudioPath,
	)

	loadFile := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return b
	}

	srcClient := &localFileSourceClient{
		files: map[string][]byte{
			"webm":        loadFile(webmPath),
			"mp4":         loadFile(mp4Path),
			"mka":         loadFile(mkaPath),
			"multi_audio": loadFile(multiAudioPath),
			"short":       loadFile(shortPath),
			"short_audio": loadFile(shortAudioPath),
		},
	}
	srv := NewMediaServer("lumichera_media_ffmpeg", "test", &localFileCallbackProvider{client: srcClient})

	descFor := func(handle string) *mediav1.SourceDescriptor {
		return &mediav1.SourceDescriptor{
			SourceHandle:      handle,
			SizeBytes:         int64(len(srcClient.files[handle])),
			MaxReadChunkBytes: 256 * 1024,
		}
	}

	transcodeAndProbe := func(t *testing.T, name string, req *mediav1.TranscodeSegmentRequest) ffprobeResult {
		t.Helper()
		st := &captureTranscodeStream{ctx: context.Background()}
		if err := srv.TranscodeSegment(req, st); err != nil {
			t.Fatalf("%s: TranscodeSegment failed: %v", name, err)
		}
		if st.header == nil || st.footer == nil {
			t.Fatalf("%s: missing header=%v or footer=%v", name, st.header != nil, st.footer != nil)
		}
		if st.data.Len() == 0 || st.footer.GetBytesWritten() != int64(st.data.Len()) {
			t.Fatalf("%s: empty or mismatched output bytes: buf=%d footer=%d", name, st.data.Len(), st.footer.GetBytesWritten())
		}
		outPath := filepath.Join(tmpDir, name+".ts")
		if err := os.WriteFile(outPath, st.data.Bytes(), 0600); err != nil {
			t.Fatalf("%s: write output: %v", name, err)
		}
		return probeFilePackets(t, ffprobeBin, outPath)
	}

	t.Run("H1_H2_WebM_0_4s_Fps0", func(t *testing.T) {
		res := transcodeAndProbe(t, "webm_0_4_fps0", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("webm"),
			StartTimeSeconds: 0,
			DurationSeconds:  4,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
			Fps:              0,
		})
		vPkts, aPkts := countPackets(res)
		if vPkts < 80 {
			t.Fatalf("expected >=80 video packets for 4s@30fps, got %d", vPkts)
		}
		if aPkts < 120 {
			t.Fatalf("expected >=120 AAC audio packets for 4s@48kHz (H2), got %d", aPkts)
		}
	})

	t.Run("H2_WebM_0_4s_Fps30", func(t *testing.T) {
		res := transcodeAndProbe(t, "webm_0_4_fps30", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("webm"),
			StartTimeSeconds: 0,
			DurationSeconds:  4,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
			Fps:              30,
		})
		vPkts, aPkts := countPackets(res)
		if vPkts < 80 {
			t.Fatalf("expected >=80 video packets, got %d", vPkts)
		}
		if aPkts < 120 {
			t.Fatalf("expected >=120 AAC audio packets (H2), got %d", aPkts)
		}
	})

	t.Run("H3_WebM_Seek_2_2s", func(t *testing.T) {
		res := transcodeAndProbe(t, "webm_2_2", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("webm"),
			StartTimeSeconds: 2,
			DurationSeconds:  2,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
		})
		vPkts, aPkts := countPackets(res)
		if vPkts < 35 || aPkts < 50 {
			t.Fatalf("expected valid 2s seek output, got video=%d audio=%d", vPkts, aPkts)
		}
	})

	t.Run("H4_MP4_H264_AAC", func(t *testing.T) {
		res := transcodeAndProbe(t, "mp4_aac", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("mp4"),
			StartTimeSeconds: 0,
			DurationSeconds:  3,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
		})
		vPkts, aPkts := countPackets(res)
		if vPkts < 60 || aPkts < 90 {
			t.Fatalf("expected valid 3s MP4->TS output, got video=%d audio=%d", vPkts, aPkts)
		}
	})

	t.Run("H5_AudioOnly_MKA", func(t *testing.T) {
		res := transcodeAndProbe(t, "audio_only", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("mka"),
			StartTimeSeconds: 0,
			DurationSeconds:  2,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
		})
		_, aPkts := countPackets(res)
		if aPkts < 50 {
			t.Fatalf("expected >=50 audio packets for audio-only MKA, got %d", aPkts)
		}
	})

	t.Run("H5_MultiAudio_MKV", func(t *testing.T) {
		res := transcodeAndProbe(t, "multi_audio", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("multi_audio"),
			StartTimeSeconds: 0,
			DurationSeconds:  2,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
		})
		vPkts, aPkts := countPackets(res)
		if vPkts < 35 || aPkts < 50 {
			t.Fatalf("expected valid multi-audio MKV output, got video=%d audio=%d", vPkts, aPkts)
		}
	})

	t.Run("M1_AudioEndsBeforeSegment", func(t *testing.T) {
		res := transcodeAndProbe(t, "short_audio_seg", &mediav1.TranscodeSegmentRequest{
			Source:           descFor("short_audio"),
			StartTimeSeconds: 2,
			DurationSeconds:  2,
			TargetCodec:      "h264",
			OutputContainer:  "mpegts",
		})
		vPkts, _ := countPackets(res)
		if vPkts < 35 {
			t.Fatalf("expected >=35 video packets when audio stream has 0 frames in segment (M1), got %d", vPkts)
		}
	})

	t.Run("M5_RejectUnsupportedContainer", func(t *testing.T) {
		st := &captureTranscodeStream{ctx: context.Background()}
		err := srv.TranscodeSegment(&mediav1.TranscodeSegmentRequest{
			Source:          descFor("mp4"),
			OutputContainer: "mp4",
		}, st)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument for mp4 container, got %v", err)
		}
	})

	t.Run("H7_ShortVideo_ExtractFrame", func(t *testing.T) {
		st := &captureExtractFrameStream{ctx: context.Background()}
		err := srv.ExtractFrame(&mediav1.ExtractFrameRequest{
			Source:           descFor("short"),
			TimestampSeconds: 0,
		}, st)
		if err != nil {
			t.Fatalf("ExtractFrame on 0.12s video failed (H7): %v", err)
		}
		if st.header == nil || st.data.Len() == 0 {
			t.Fatalf("expected non-empty PNG output")
		}
		img, err := png.Decode(bytes.NewReader(st.data.Bytes()))
		if err != nil {
			t.Fatalf("decode png: %v", err)
		}
		if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 180 {
			t.Fatalf("unexpected image dimensions: %v", img.Bounds())
		}
	})

	t.Run("ExtractFrame_ExactTimestamp", func(t *testing.T) {
		st := &captureExtractFrameStream{ctx: context.Background()}
		err := srv.ExtractFrame(&mediav1.ExtractFrameRequest{
			Source:           descFor("mp4"),
			TimestampSeconds: 2,
		}, st)
		if err != nil {
			t.Fatalf("ExtractFrame at 2s failed: %v", err)
		}
		img, err := png.Decode(bytes.NewReader(st.data.Bytes()))
		if err != nil {
			t.Fatalf("decode png: %v", err)
		}
		if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 180 {
			t.Fatalf("unexpected dimensions: %v", img.Bounds())
		}
	})

	t.Run("Probe_H264_CodecString", func(t *testing.T) {
		resp, err := srv.Probe(context.Background(), &mediav1.ProbeRequest{
			Source: descFor("mp4"),
		})
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if resp.GetWidth() != 320 || resp.GetHeight() != 180 {
			t.Fatalf("unexpected probe size: %dx%d", resp.GetWidth(), resp.GetHeight())
		}
		if resp.GetVideoCodec() == "" || len(resp.GetVideoCodec()) != len("avc1.64001E") {
			t.Fatalf("unexpected H264 HtmlCodecs string: %q", resp.GetVideoCodec())
		}
	})
}

func TestSourceReaderSeekAndWriterNonSeekable(t *testing.T) {
	payload := []byte("0123456789abcdef")
	fc := &fakeSourceClient{data: payload}

	// totalSize 未知（0）时，SeekEnd 与 AVSEEK_SIZE 必须报错。
	unknownReader, err := NewRemoteSourceReader(context.Background(), fc, &mediav1.SourceDescriptor{
		SourceHandle: "u",
		SizeBytes:    0,
	})
	if err != nil {
		t.Fatalf("new reader: %v", err)
	}
	if _, err := unknownReader.Seek(0, io.SeekEnd); err == nil {
		t.Fatal("expected SeekEnd to fail when totalSize is unknown (0)")
	}
	if _, err := unknownReader.Seek(0, avSeekSize); err == nil {
		t.Fatal("expected AVSEEK_SIZE to fail when totalSize is unknown (0)")
	}

	// totalSize 已知时，AVSEEK_SIZE 返回文件总大小，SeekEnd 正确定位。
	knownReader, err := NewRemoteSourceReader(context.Background(), fc, &mediav1.SourceDescriptor{
		SourceHandle: "k",
		SizeBytes:    int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("new reader: %v", err)
	}
	if sz, err := knownReader.Seek(0, avSeekSize); err != nil || sz != int64(len(payload)) {
		t.Fatalf("AVSEEK_SIZE = (%d, %v), want (%d, nil)", sz, err, len(payload))
	}
	if pos, err := knownReader.Seek(-4, io.SeekEnd); err != nil || pos != int64(len(payload)-4) {
		t.Fatalf("SeekEnd(-4) = (%d, %v), want (%d, nil)", pos, err, len(payload)-4)
	}

	// SegmentStreamWriter 声明不可 Seek 且 Seek 返回错误。
	w := NewSegmentStreamWriter("mpegts", nil, func([]byte) error { return nil })
	if w.Seekable() {
		t.Fatal("SegmentStreamWriter must report Seekable() == false")
	}
	if _, err := w.Seek(0, io.SeekStart); err == nil {
		t.Fatal("SegmentStreamWriter.Seek must return an error")
	}
}

func TestRotateImageIfNeededNonZeroOriginRGBA(t *testing.T) {
	// 构造原点非 (0,0) 的 *image.RGBA（非 NRGBA，触发拷贝转换分支）。
	full := image.NewRGBA(image.Rect(0, 0, 10, 10))
	sub := full.SubImage(image.Rect(4, 5, 6, 6)) // 2x1，Min=(4,5)
	red := color.RGBA{R: 255, A: 255}
	blue := color.RGBA{B: 255, A: 255}
	full.SetRGBA(4, 5, red)
	full.SetRGBA(5, 5, blue)

	rot := rotateImageIfNeeded(sub, 90.3)
	if rot.Bounds().Dx() != 1 || rot.Bounds().Dy() != 2 {
		t.Fatalf("rotated bounds = %v, want 1x2", rot.Bounds())
	}
	r0, g0, b0, a0 := rot.At(0, 0).RGBA()
	r1, g1, b1, a1 := rot.At(0, 1).RGBA()
	if r0 == 0 || g0 != 0 || b0 != 0 || a0 == 0 {
		t.Fatalf("pixel (0,0) = (%d,%d,%d,%d), want red", r0, g0, b0, a0)
	}
	if r1 != 0 || g1 != 0 || b1 == 0 || a1 == 0 {
		t.Fatalf("pixel (0,1) = (%d,%d,%d,%d), want blue", r1, g1, b1, a1)
	}
}

func TestRecoverInterceptors(t *testing.T) {
	_, err := recoverUnaryInterceptor(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/test/Unary"}, func(context.Context, any) (any, error) {
		panic("boom unary")
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("unary recover code = %v, want Internal (err=%v)", status.Code(err), err)
	}

	err = recoverStreamInterceptor(nil, nil, &grpc.StreamServerInfo{FullMethod: "/test/Stream"}, func(any, grpc.ServerStream) error {
		panic("boom stream")
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("stream recover code = %v, want Internal (err=%v)", status.Code(err), err)
	}
}
