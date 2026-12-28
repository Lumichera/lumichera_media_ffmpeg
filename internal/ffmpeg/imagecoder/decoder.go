package imagecoder

import (
	"errors"
	"fmt"
	"image"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
)

var errLimitSizeReached = errors.New("limit size")

type ToImageDecoderContext struct {
	inStreamContext *wrapper.StreamContext
	hardwareContext *wrapper.HardwareDeviceContext

	gopSize   int
	limitSize int

	imageFormat  astiav.PixelFormat
	imageContext *ImageContext
	curGopSize   int
	curLimitSize int

	scaleRate int

	targetTimestampSec float64
	lastFallbackImage  image.Image

	imgChan chan image.Image
}

func NewToImageDecoderContext(inStreamContext *wrapper.StreamContext, hardwareContext *wrapper.HardwareDeviceContext, imgChan chan image.Image, gopSize int, limitSize int, scaleRate int, imageFormat astiav.PixelFormat) *ToImageDecoderContext {
	return &ToImageDecoderContext{
		inStreamContext: inStreamContext,
		hardwareContext: hardwareContext,
		gopSize:         gopSize,
		limitSize:       limitSize,
		scaleRate:       scaleRate,
		imgChan:         imgChan,
		imageFormat:     imageFormat,
	}
}

// SetTargetTimestamp 设置精确截图的目标时间点（秒）；解码器会解码到 PTS >= targetSec 的第一帧，
// 若到达 EOF 仍未达到目标时间点则回退输出最后一帧。
func (t *ToImageDecoderContext) SetTargetTimestamp(sec float64) {
	t.targetTimestampSec = sec
}

func (t *ToImageDecoderContext) frameToImage(inStream *wrapper.CodecWraper, fromFrame, toFrame, bufferFrame *astiav.Frame) (image.Image, error) {
	srcFrame := fromFrame
	inIsHardware := fromFrame.PixelFormat().Descriptor().Flags().Has(astiav.PixelFormatDescriptorFlagHwAccel)
	if inIsHardware {
		bufferFrame.Unref()
		if err := fromFrame.TransferHardwareData(bufferFrame); err != nil {
			if t.hardwareContext != nil && inStream.UseHardware() {
				return nil, fmt.Errorf("transfer hardware frame failed: %w", utils.AnnotateHardwareError(err))
			}
			return nil, fmt.Errorf("transfer hardware frame failed: %w", err)
		}
		srcFrame = bufferFrame
	}

	if t.imageContext == nil {
		toFrame.SetPixelFormat(t.imageFormat)
		toFrame.SetWidth(srcFrame.Width() / (t.scaleRate + 1))
		toFrame.SetHeight(srcFrame.Height() / (t.scaleRate + 1))
		imageContext, err := newImageContext(srcFrame, toFrame)
		if err != nil {
			return nil, err
		}
		t.imageContext = imageContext
	}

	return t.imageContext.ScaleFrame(srcFrame, toFrame)
}

func (t *ToImageDecoderContext) drainFrames(inStream *wrapper.CodecWraper, fromFrame, toFrame, bufferFrame *astiav.Frame) error {
	for {
		if err := inStream.CodecContext().ReceiveFrame(fromFrame); err != nil {
			if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
				return nil
			}
			if t.hardwareContext != nil && inStream.UseHardware() {
				return utils.AnnotateHardwareError(err)
			}
			return err
		}

		// 若指定了目标截图时间点，跳过目标时间点之前的帧（但缓存最新一帧作为 EOF 兜底）。
		if t.targetTimestampSec > 0 && t.limitSize == 1 {
			pts := fromFrame.Pts()
			if pts == astiav.NoPtsValue {
				pts = fromFrame.BestEffortTimestamp()
			}
			if pts != astiav.NoPtsValue {
				sec := astiav.Pts2Seconds(pts, inStream.CodecContext().TimeBase())
				if sec < t.targetTimestampSec {
					img, imgErr := t.frameToImage(inStream, fromFrame, toFrame, bufferFrame)
					fromFrame.Unref()
					bufferFrame.Unref()
					if imgErr != nil {
						return imgErr
					}
					t.lastFallbackImage = img
					continue
				}
			}
		}

		if t.curGopSize >= t.gopSize {
			t.curGopSize = 0
		}

		if t.curGopSize == 0 {
			img, err := t.frameToImage(inStream, fromFrame, toFrame, bufferFrame)
			fromFrame.Unref()
			bufferFrame.Unref()
			if err != nil {
				return err
			}
			t.lastFallbackImage = nil
			t.imgChan <- img
		} else {
			fromFrame.Unref()
		}

		t.curGopSize++
		t.curLimitSize++

		if t.curLimitSize >= t.limitSize {
			return errLimitSizeReached
		}
	}
}

func (t *ToImageDecoderContext) decoding(fromFrame *astiav.Frame, toFrame *astiav.Frame, bufferFrame *astiav.Frame, pkt *astiav.Packet) error {

	inputContext := t.inStreamContext

	// Read frame
	if err := inputContext.ReadFrame(pkt); err != nil {
		if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
			return err
		}
		return err
	}

	// Make sure to unreference the packet
	defer pkt.Unref()

	inStreamIndex := pkt.StreamIndex()

	// Get stream
	inStream, ok := inputContext.Codecs()[inStreamIndex]
	if !ok {
		return nil
	}

	if inStream.MediaType() != astiav.MediaTypeVideo {
		return nil
	}

	outStreamIndex := inStream.MediaType().Value()
	pkt.SetStreamIndex(outStreamIndex)

	// Update packet
	pkt.RescaleTs(inStream.Stream().TimeBase(), inStream.CodecContext().TimeBase())

	// Send packet
	if err := inStream.CodecContext().SendPacket(pkt); err != nil {
		if t.hardwareContext != nil && inStream.UseHardware() {
			return utils.AnnotateHardwareError(err)
		}
		return err
	}

	return t.drainFrames(inStream, fromFrame, toFrame, bufferFrame)
}

func (t *ToImageDecoderContext) DecodeToImage() (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("decoder panic: %v", recovered)
		}
	}()
	defer func() {
		if t.imageContext != nil {
			t.imageContext.Free()
			t.imageContext = nil
		}
	}()

	// Handle ffmpeg logs
	utils.ActiveLog()

	fromFrame := astiav.AllocFrame()
	defer fromFrame.Free()

	toFrame := astiav.AllocFrame()
	defer toFrame.Free()

	bufferFrame := astiav.AllocFrame()
	defer bufferFrame.Free()

	if t.hardwareContext != nil && t.hardwareContext.Context() != nil {
		hardwareFramesConstraints := t.hardwareContext.Context().HardwareFramesConstraints()
		if hardwareFramesConstraints != nil {
			validSoftwarePixelFormats := hardwareFramesConstraints.ValidSoftwarePixelFormats()
			if len(validSoftwarePixelFormats) > 0 {
				bufferFrame.SetPixelFormat(validSoftwarePixelFormats[0])
			}
			hardwareFramesConstraints.Free()
		}
	}

	pkt := astiav.AllocPacket()
	defer pkt.Free()

	for {
		err = t.decoding(fromFrame, toFrame, bufferFrame, pkt)
		if err == nil {
			continue
		}
		if errors.Is(err, errLimitSizeReached) {
			return nil
		}
		if errors.Is(err, astiav.ErrEof) {
			// 文件结尾冲刷视频解码器，避免短视频或靠近结尾的时间点丢失解码器内部缓存帧。
			if videoStream := t.inStreamContext.FindCodecContext(astiav.MediaTypeVideo); videoStream != nil {
				if sendErr := videoStream.CodecContext().SendPacket(nil); sendErr != nil && !errors.Is(sendErr, astiav.ErrEof) {
					if t.hardwareContext != nil && videoStream.UseHardware() {
						return utils.AnnotateHardwareError(sendErr)
					}
					return sendErr
				}
				if flushErr := t.drainFrames(videoStream, fromFrame, toFrame, bufferFrame); flushErr != nil && !errors.Is(flushErr, errLimitSizeReached) {
					return flushErr
				}
			}
			if t.curLimitSize == 0 && t.lastFallbackImage != nil {
				t.imgChan <- t.lastFallbackImage
				t.lastFallbackImage = nil
			}
			return nil
		}
		if errors.Is(err, astiav.ErrEagain) {
			continue
		}
		if t.hardwareContext != nil {
			return utils.AnnotateHardwareError(err)
		}
		return err
	}
}
