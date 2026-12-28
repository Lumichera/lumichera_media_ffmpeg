// Package transcoder 中的音频重采样器
// 实现 FrameHandlerContext，用于在转码时统一音频格式（采样率、通道布局、采样格式），
// 并与 transcode.encodeFromHandler 的 OnStart -> OnHandle 循环配合。

package transcoder

import (
	"fmt"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

const (
	defaultAudioFrameSamples = 1024
	extraResampleSamples     = 256
)

// resampleAudioContext 音频重采样上下文
// 将解码后的音频帧重采样到编码器所需格式，并通过 FIFO 按编码器 frame_size 输出。
type resampleAudioContext struct {
	// 目标格式（与编码器一致）
	toSampleFormat  astiav.SampleFormat
	toSampleRate    int
	toChannelLayout astiav.ChannelLayout
	// 编码器每帧采样数，用于从 FIFO 读出
	frameSize int

	// 重采样输出缓冲帧（仅当需要重采样时使用）
	resampledFrame *astiav.Frame
	// 交给 OnHandle 填充并返回的帧（目标格式、frame_size 大小）
	outFrame *astiav.Frame

	fifo   *astiav.AudioFifo
	swrCtx *astiav.SoftwareResampleContext
	// 同格式且采样数精确匹配编码器 frame_size 时，避免走 FIFO 和合成 PTS，直接把解码帧送编码器。
	directPass bool
	// 一旦进入过 FIFO 路径，后续帧均持续走 FIFO，避免乱序或残留采样卡在 FIFO 中。
	usedFifo bool
	// EOF 冲刷标记：允许读出 FIFO 中不足一帧的尾部采样。
	flushing bool
	// 用于输出 PTS 递增（单位固定为 1/toSampleRate，即采样数）
	ptsOffset      int64
	ptsInitialized bool
	// 首帧输入 PTS（已换算到 1/toSampleRate 时间基），用于继承 seek 后的起始时间戳
	firstInputPts    int64
	firstPtsCaptured bool
}

// NewResamplerAudioContext 创建实现 FrameHandlerContext 的音频重采样器
func NewResamplerAudioContext() FrameHandlerContext {
	return &resampleAudioContext{}
}

// needFormatConvert 判断当前帧是否需要经过 SwrContext 转换采样率/采样格式/声道数。
func (r *resampleAudioContext) needFormatConvert(frame *astiav.Frame) bool {
	if frame.SampleRate() != r.toSampleRate || frame.SampleFormat() != r.toSampleFormat {
		return true
	}
	if frame.ChannelLayout().Channels() != r.toChannelLayout.Channels() {
		return true
	}
	return false
}

// convertAndWriteFIFO 将 src（可为 nil 表示冲刷 SwrContext 延迟缓冲）转换为目标格式并写入 FIFO。
func (r *resampleAudioContext) convertAndWriteFIFO(src *astiav.Frame) (int, error) {
	if r.swrCtx == nil {
		r.swrCtx = astiav.AllocSoftwareResampleContext()
		if r.swrCtx == nil {
			return 0, fmt.Errorf("resampler: 分配 SwrContext 失败")
		}
	}
	if r.resampledFrame == nil {
		r.resampledFrame = astiav.AllocFrame()
		if r.resampledFrame == nil {
			return 0, fmt.Errorf("resampler: 分配重采样缓冲帧失败")
		}
	}

	// 每次转换前 Unref 释放旧缓冲，让 swr_convert_frame 按本次实际输入与内部延迟动态计算
	// 输出采样数并重新分配缓冲，避免固定按首帧大小分配导致变长帧在 SwrContext 内积压。
	r.resampledFrame.Unref()
	r.resampledFrame.SetSampleRate(r.toSampleRate)
	r.resampledFrame.SetSampleFormat(r.toSampleFormat)
	r.resampledFrame.SetChannelLayout(r.toChannelLayout)

	if err := r.swrCtx.ConvertFrame(src, r.resampledFrame); err != nil {
		return 0, fmt.Errorf("resampler: 重采样失败: %w", err)
	}
	nbOut := r.resampledFrame.NbSamples()
	if nbOut <= 0 {
		return 0, nil
	}
	if err := r.writeToFIFO(r.resampledFrame); err != nil {
		return 0, err
	}
	return nbOut, nil
}

func (r *resampleAudioContext) writeToFIFO(src *astiav.Frame) error {
	if src == nil || src.NbSamples() <= 0 {
		return nil
	}
	if r.fifo == nil {
		initSamples := src.NbSamples() * 2
		if r.frameSize*2 > initSamples {
			initSamples = r.frameSize * 2
		}
		if initSamples <= 0 {
			initSamples = defaultAudioFrameSamples * 2
		}
		r.fifo = astiav.AllocAudioFifo(r.toSampleFormat, r.toChannelLayout.Channels(), initSamples)
		if r.fifo == nil {
			return fmt.Errorf("resampler: 分配 AudioFifo 失败")
		}
	}
	if _, err := r.fifo.Write(src); err != nil {
		return fmt.Errorf("resampler: 写入 FIFO 失败: %w", err)
	}
	return nil
}

// OnStart 在每收到一帧解码结果时被调用（frame == nil 表示 EOF 冲刷）：
// 确定目标格式、初始化资源，并将本帧写入 FIFO（必要时先重采样），返回供 OnHandle 使用的输出帧。
func (r *resampleAudioContext) OnStart(frame *astiav.Frame, _ *wrapper.HardwareDeviceContext, inStreamContext *wrapper.StreamContext, outStreamContext *wrapper.StreamContext, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper) (*astiav.Frame, error) {
	outContext := outStreamContext.FindCodecContext(astiav.MediaTypeAudio)
	if outContext == nil {
		return nil, fmt.Errorf("resampler: 未找到输出音频流")
	}

	// EOF 冲刷路径：冲刷 SwrContext 内部延迟样本并允许 OnHandle 排出 FIFO 剩余尾部样本。
	if frame == nil {
		if outContext.CodecContext() == nil {
			return nil, nil
		}
		r.flushing = true
		r.directPass = false
		if r.swrCtx != nil && r.toSampleRate > 0 {
			for {
				nbOut, err := r.convertAndWriteFIFO(nil)
				if err != nil {
					return nil, err
				}
				if nbOut <= 0 {
					break
				}
			}
		}
		if r.fifo == nil || r.fifo.Size() <= 0 {
			return nil, nil
		}
		if r.outFrame == nil {
			r.outFrame = astiav.AllocFrame()
		}
		return r.outFrame, nil
	}

	r.flushing = false

	outCodec := outContext.Codec()
	if outCodec == nil {
		return nil, fmt.Errorf("resampler: 输出编码器为空")
	}
	sfs := outCodec.SampleFormats()
	if len(sfs) == 0 {
		return nil, fmt.Errorf("resampler: 编码器不支持任何采样格式")
	}

	// 目标格式：若编码器已初始化则与其一致，否则用编码器首选格式 + 当前帧的采样率/通道
	encoderFrameSize := 0
	if outContext.CodecContext() != nil {
		r.toSampleRate = outContext.CodecContext().SampleRate()
		r.toChannelLayout = outContext.CodecContext().ChannelLayout()
		r.toSampleFormat = outContext.CodecContext().SampleFormat()
		if r.toSampleRate <= 0 {
			r.toSampleRate = frame.SampleRate()
		}
		if !r.toChannelLayout.Valid() {
			r.toChannelLayout = frame.ChannelLayout()
		}
		if r.toSampleFormat == astiav.SampleFormatNone {
			r.toSampleFormat = sfs[0]
		}
		encoderFrameSize = outContext.CodecContext().FrameSize()
		r.frameSize = encoderFrameSize
	} else {
		r.toSampleFormat = sfs[0]
		r.toSampleRate = frame.SampleRate()
		r.toChannelLayout = frame.ChannelLayout()
		r.frameSize = 0
	}
	if r.frameSize <= 0 {
		r.frameSize = defaultAudioFrameSamples
	}

	needConvert := r.needFormatConvert(frame)

	// 仅在同编解码器、同格式、尚未使用过 FIFO，且每帧采样数精确等于编码器 frame_size 时才允许直通。
	// 否则（如 MP4 AAC 首帧被裁短为 480 采样或 HE-AAC 2048 采样）必须经 FIFO 按 frame_size 重新分帧。
	sameCodec := inStream != nil && outStream != nil &&
		inStream.Codec() != nil && outStream.Codec() != nil &&
		inStream.Codec().ID() == outStream.Codec().ID()
	exactFrameSize := encoderFrameSize > 0 && frame.NbSamples() == encoderFrameSize
	canDirectPass := sameCodec && !needConvert && !r.usedFifo && exactFrameSize

	if canDirectPass {
		r.directPass = true
		return frame, nil
	}

	// 首次进入 FIFO 路径时，把输入帧 PTS 从输入时间基换算到 1/toSampleRate 单位再累加采样数。
	if !r.firstPtsCaptured {
		pts := frame.Pts()
		if pts == astiav.NoPtsValue {
			pts = frame.BestEffortTimestamp()
		}
		if pts != astiav.NoPtsValue && r.toSampleRate > 0 && inStream != nil && inStream.CodecContext() != nil {
			r.firstInputPts = astiav.RescaleQ(pts, inStream.CodecContext().TimeBase(), astiav.NewRational(1, r.toSampleRate))
			r.firstPtsCaptured = true
		}
	}

	r.directPass = false
	r.usedFifo = true

	if needConvert {
		if _, err := r.convertAndWriteFIFO(frame); err != nil {
			return nil, err
		}
	} else {
		if err := r.writeToFIFO(frame); err != nil {
			return nil, err
		}
	}

	if r.outFrame == nil {
		r.outFrame = astiav.AllocFrame()
	}
	return r.outFrame, nil
}

// OnHandle 从 FIFO 中按 frame_size 读取一帧并返回；数据不足时返回 nil 以结束本轮循环。
func (r *resampleAudioContext) OnHandle(f *astiav.Frame, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper) (*astiav.Frame, *astiav.Rational, error) {
	if r.directPass {
		r.directPass = false
		tb := inStream.CodecContext().TimeBase()
		return f, &tb, nil
	}

	frameSize := r.frameSize
	if outStream != nil && outStream.CodecContext() != nil && outStream.CodecContext().FrameSize() > 0 {
		frameSize = outStream.CodecContext().FrameSize()
	}
	if frameSize <= 0 {
		frameSize = defaultAudioFrameSamples
	}

	if r.fifo == nil {
		return nil, nil, nil
	}
	avail := r.fifo.Size()
	readSamples := frameSize
	if r.flushing {
		if avail <= 0 {
			return nil, nil, nil
		}
		if avail < readSamples {
			readSamples = avail
		}
	} else {
		if avail < frameSize {
			return nil, nil, nil
		}
	}

	f.Unref()
	f.SetNbSamples(readSamples)
	f.SetSampleRate(r.toSampleRate)
	f.SetSampleFormat(r.toSampleFormat)
	f.SetChannelLayout(r.toChannelLayout)
	if err := f.AllocBuffer(0); err != nil {
		return nil, nil, fmt.Errorf("resampler: 输出帧 AllocBuffer 失败: %w", err)
	}

	n, err := r.fifo.Read(f)
	if err != nil {
		return nil, nil, fmt.Errorf("resampler: 从 FIFO 读取失败: %w", err)
	}
	if n <= 0 {
		return nil, nil, nil
	}

	// 首帧输出时继承输入首帧 PTS（已换算为 1/toSampleRate 单位），用独立布尔值避免首帧为 0 或负值时重复重置。
	if !r.ptsInitialized {
		if r.firstPtsCaptured {
			r.ptsOffset = r.firstInputPts
		}
		r.ptsInitialized = true
	}
	f.SetPts(r.ptsOffset)
	r.ptsOffset += int64(n)
	f.SetNbSamples(n)

	tb := astiav.NewRational(1, r.toSampleRate)
	return f, &tb, nil
}

// OnEnd 每轮 encodeFromHandler 结束时调用，此处仅做轻量清理（不释放 FIFO/Swr/帧，以便下一轮继续使用）。
func (r *resampleAudioContext) OnEnd() error {
	return nil
}

// Free 释放重采样器占用的所有资源。
func (r *resampleAudioContext) Free() {
	if r.resampledFrame != nil {
		r.resampledFrame.Unref()
		r.resampledFrame.Free()
		r.resampledFrame = nil
	}
	if r.outFrame != nil {
		r.outFrame.Unref()
		r.outFrame.Free()
		r.outFrame = nil
	}
	if r.fifo != nil {
		r.fifo.Free()
		r.fifo = nil
	}
	if r.swrCtx != nil {
		r.swrCtx.Free()
		r.swrCtx = nil
	}
}
