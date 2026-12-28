package transcoder

import (
	"errors"
	"fmt"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

type videoFilter struct {
	content string

	inited bool

	inputs  *astiav.FilterInOut
	outputs *astiav.FilterInOut

	bufferFrame *astiav.Frame
	testFrame   *astiav.Frame

	filterGraph *astiav.FilterGraph

	hardwareFramesContext *astiav.HardwareFramesContext

	buffersinkContext *astiav.BuffersinkFilterContext
	buffersrcContext  *astiav.BuffersrcFilterContext

	bufferPixelFormat astiav.PixelFormat
	isHardwareFilter  bool
}

func NewVideoFilter(content string) FrameHandlerContext {
	vf := videoFilter{
		content: content,
	}
	return &vf
}

func (filter *videoFilter) hasHardwareFilter() (bool, error) {

	fgs, err := filter.filterGraph.ParseSegment(filter.content)
	if err != nil {
		return false, err
	}
	defer fgs.Free()

	isHardwareFilter := false

	for _, chain := range fgs.Chains() {
		for _, filterParams := range chain.Filters() {
			filter := astiav.FindFilterByName(filterParams.FilterName())
			if filter == nil {
				continue
			}
			if filter.Flags().Has(astiav.FilterFlagHardwareDevice) {
				isHardwareFilter = true
				break
			}
		}
	}

	return isHardwareFilter, nil
}

func (filter *videoFilter) initVideoFilter(f *astiav.Frame, hardwareDeviceContext *wrapper.HardwareDeviceContext, inputContext *wrapper.StreamContext, outputContext *wrapper.StreamContext) (err error) {

	if filter.inited {
		return
	}

	inVideoCodecContext := inputContext.FindCodecContext(astiav.MediaTypeVideo)
	if inVideoCodecContext == nil {
		err = errors.New("main: video codec context is nil")
		return
	}

	outVideoCodecContext := outputContext.FindCodecContext(astiav.MediaTypeVideo)
	if outVideoCodecContext == nil {
		err = errors.New("main: video codec context is nil")
		return
	}

	deCodecContext := inVideoCodecContext.CodecContext()

	if filter.filterGraph = astiav.AllocFilterGraph(); filter.filterGraph == nil {
		err = errors.New("main: graph is nil")
		return
	}

	// Allocate outputs
	filter.outputs = astiav.AllocFilterInOut()
	if filter.outputs == nil {
		err = errors.New("main: outputs is nil")
		return
	}

	// Allocate inputs
	filter.inputs = astiav.AllocFilterInOut()
	if filter.inputs == nil {
		err = errors.New("main: inputs is nil")
		return
	}

	// Create buffersrc context parameters
	buffersrcContextParameters := astiav.AllocBuffersrcFilterContextParameters()
	defer buffersrcContextParameters.Free()

	// if params.PixelFormat == astiav.PixelFormatNone {
	// 	pfs := outputContext..codec.PixelFormats()
	// 	params.PixelFormat = pfs[0]
	// }

	// Switch on media type
	var pixelFormat astiav.PixelFormat
	var buffersrc, buffersink *astiav.Filter
	var hardwareFramesContext *astiav.HardwareFramesContext

	buffersrc = astiav.FindFilterByName("buffer")

	hasHardwareFilter, err := filter.hasHardwareFilter()
	if err != nil {
		return err
	}

	filter.isHardwareFilter = hasHardwareFilter

	fHardwareFramesContext := f.HardwareFramesContext()
	if hasHardwareFilter {
		hardwareFramesContext = fHardwareFramesContext
		if hardwareFramesContext != nil {
			buffersrcContextParameters.SetHardwareFramesContext(hardwareFramesContext)
			pixelFormat = deCodecContext.PixelFormat()
		} else if hardwareDeviceContext != nil && hardwareDeviceContext.Context() != nil {

			hardwareFramesContext = astiav.AllocHardwareFramesContext(hardwareDeviceContext.Context())
			if hardwareFramesContext == nil {
				err = errors.New("main: hfc is nil")
				return
			}
			filter.hardwareFramesContext = hardwareFramesContext

			hfConstraints := hardwareDeviceContext.Context().HardwareFramesConstraints()
			if hfConstraints == nil {
				err = errors.New("main: hardware frames constraints is nil")
				return
			}
			defer hfConstraints.Free()

			validHardwarePixelFormats := hfConstraints.ValidHardwarePixelFormats()
			validSoftwarePixelFormats := hfConstraints.ValidSoftwarePixelFormats()
			if len(validHardwarePixelFormats) == 0 || len(validSoftwarePixelFormats) == 0 {
				err = errors.New("main: hardware frames constraints have no valid pixel format")
				return
			}

			hardwareFramesContext.SetWidth(deCodecContext.Width())
			hardwareFramesContext.SetHeight(deCodecContext.Height())
			hardwareFramesContext.SetHardwarePixelFormat(validHardwarePixelFormats[0])
			hardwareFramesContext.SetSoftwarePixelFormat(validSoftwarePixelFormats[0])
			hardwareFramesContext.SetInitialPoolSize(5)

			if err = hardwareFramesContext.Initialize(); err != nil {
				err = fmt.Errorf("main: initializing filter hardware frames context failed: %w", err)
				return
			}

			buffersrcContextParameters.SetHardwareFramesContext(hardwareFramesContext)

			pixelFormat = hardwareFramesContext.HardwarePixelFormat()
		}
	} else if fHardwareFramesContext != nil {
		pixelFormat = fHardwareFramesContext.SoftwarePixelFormat()
	} else {
		pixelFormat = deCodecContext.PixelFormat()
	}

	buffersrcContextParameters.SetWidth(deCodecContext.Width())
	buffersrcContextParameters.SetHeight(deCodecContext.Height())
	buffersrcContextParameters.SetPixelFormat(pixelFormat)
	buffersrcContextParameters.SetSampleAspectRatio(deCodecContext.SampleAspectRatio())
	buffersrcContextParameters.SetTimeBase(deCodecContext.TimeBase())
	buffersink = astiav.FindFilterByName("buffersink")

	// Check filters
	if buffersrc == nil {
		err = errors.New("main: buffersrc is nil")
		return
	}
	if buffersink == nil {
		err = errors.New("main: buffersink is nil")
		return
	}

	const srcLabel = "in"   // 与 outputsInOut.SetName() 一致
	const sinkLabel = "out" // 与 inputsInOut.SetName() 一致

	// Create filter contexts
	if filter.buffersrcContext, err = filter.filterGraph.NewBuffersrcFilterContext(buffersrc, srcLabel); err != nil {
		err = fmt.Errorf("main: creating buffersrc context failed: %w", err)
		return
	}

	// Set buffersrc context parameters
	if err = filter.buffersrcContext.SetParameters(buffersrcContextParameters); err != nil {
		err = fmt.Errorf("main: setting buffersrc context parameters failed: %w", err)
		return
	}

	if err = filter.buffersrcContext.Initialize(nil); err != nil {
		err = fmt.Errorf("main: initializing buffersrc context failed: %w", err)
		return
	}

	if filter.buffersinkContext, err = filter.filterGraph.NewBuffersinkFilterContext(buffersink, sinkLabel); err != nil {
		err = fmt.Errorf("main: creating buffersink context failed: %w", err)
		return
	}

	if hardwareFramesContext != nil {
		pfs := make([]astiav.PixelFormat, 0, 1)
		pfs = append(pfs, hardwareFramesContext.HardwarePixelFormat())
		filter.buffersinkContext.Options().SetPixelFormats(pfs)
	}
	// Update outputs
	fiterContext := filter.buffersrcContext.FilterContext()
	filter.outputs.SetName(srcLabel)
	filter.outputs.SetFilterContext(fiterContext)
	filter.outputs.SetPadIdx(0)
	filter.outputs.SetNext(nil)

	// Update inputs
	fiterContext = filter.buffersinkContext.FilterContext()
	filter.inputs.SetName(sinkLabel)
	filter.inputs.SetFilterContext(fiterContext)
	filter.inputs.SetPadIdx(0)
	filter.inputs.SetNext(nil)

	if err = filter.filterGraph.ParsePtr(filter.content, filter.inputs, filter.outputs); err != nil {
		err = fmt.Errorf("main: parsing filter failed: %w", err)
		return
	}

	if hasHardwareFilter && hardwareDeviceContext != nil && hardwareDeviceContext.Context() != nil {
		// Loop through filters
		for _, f := range filter.filterGraph.Filters() {
			// Filter doesn't handle hardware devices
			if !f.Filter().Flags().Has(astiav.FilterFlagHardwareDevice) {
				continue
			}
			// Update hardware device context
			f.SetHardwareDeviceContext(hardwareDeviceContext.Context())
		}
	}

	// Configure
	if err = filter.filterGraph.Configure(); err != nil {
		err = fmt.Errorf("main: configuring filter failed: %w", err)
		return
	}

	filter.bufferPixelFormat = pixelFormat
	filter.inited = true

	filter.bufferFrame = astiav.AllocFrame()

	return
}

func (filter *videoFilter) OnStart(srcFrame *astiav.Frame, hardwareDeviceContext *wrapper.HardwareDeviceContext, inStreamContext *wrapper.StreamContext, outStreamContext *wrapper.StreamContext, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper) (*astiav.Frame, error) {
	// EOF 冲刷：尚未收到任何视频帧时不初始化滤镜，直接返回 nil；已初始化则向 buffersrc 发送 EOF。
	if srcFrame == nil {
		if !filter.inited {
			return nil, nil
		}
		if err := filter.buffersrcContext.AddFrame(nil, astiav.NewBuffersrcFlags()); err != nil {
			return nil, fmt.Errorf("main: flushing video filter failed: %w", err)
		}
		return filter.bufferFrame, nil
	}

	err := filter.initVideoFilter(srcFrame, hardwareDeviceContext, inStreamContext, outStreamContext)
	if err != nil {
		return nil, err
	}

	var frame *astiav.Frame
	var dstFrame *astiav.Frame
	var flags astiav.BuffersrcFlags = astiav.NewBuffersrcFlags()

	var srcHardwareFramesContext *astiav.HardwareFramesContext
	var dstHardwareFramesContext *astiav.HardwareFramesContext

	if srcFrame != nil {

		// Allocate frame

		srcHardwareFramesContext = srcFrame.HardwareFramesContext()
		if filter.isHardwareFilter {
			if srcHardwareFramesContext == nil {
				dstHardwareFramesContext = filter.hardwareFramesContext
			} else {
				dstHardwareFramesContext = srcHardwareFramesContext
			}
		}

		// must free frame
		// otherwise the gpu memory will continue to increase

		if srcHardwareFramesContext != nil && dstHardwareFramesContext != nil {
			srcHardwarePixelFormat := srcHardwareFramesContext.HardwarePixelFormat()
			dstHardwarePixelFormat := dstHardwareFramesContext.HardwarePixelFormat()
			if srcHardwarePixelFormat != dstHardwarePixelFormat {
				return nil, errors.New("main: hardware pixel formats are different")
			}
			frame = srcFrame
			flags = astiav.NewBuffersrcFlags(astiav.BuffersrcFlagKeepRef)
		} else if dstHardwareFramesContext == nil && srcHardwareFramesContext == nil {
			frame = srcFrame
			flags = astiav.NewBuffersrcFlags(astiav.BuffersrcFlagKeepRef)
		} else if dstHardwareFramesContext != nil {
			dstFrame = astiav.AllocFrame()
			defer dstFrame.Unref()
			defer dstFrame.Free()
			dstFrame.SetPixelFormat(dstHardwareFramesContext.HardwarePixelFormat())
			if err = dstFrame.AllocHardwareBuffer(dstHardwareFramesContext); err != nil {
				err = fmt.Errorf("main: allocating hardware buffer failed: %w", err)
				return nil, err
			}
			frame, err = filter.transferData(srcFrame, dstFrame)
		} else {
			dstFrame = astiav.AllocFrame()
			defer dstFrame.Unref()
			defer dstFrame.Free()
			dstFrame.SetPixelFormat(filter.bufferPixelFormat)
			frame, err = filter.transferData(srcFrame, dstFrame)
		}
		if err != nil {
			return nil, fmt.Errorf("main: transferring data failed: %w", err)
		}
	}

	// Add frame
	if err = filter.buffersrcContext.AddFrame(frame, flags); err != nil {
		return nil, fmt.Errorf("main: adding frame failed: %w", err)
	}

	// filter.testFrame = srcFrame

	return filter.bufferFrame, nil
}

func (filter *videoFilter) OnHandle(frame *astiav.Frame, inStream *wrapper.CodecWraper, outStream *wrapper.CodecWraper) (*astiav.Frame, *astiav.Rational, error) {

	if frame != nil {
		frame.Unref()
	}

	if err := filter.buffersinkContext.GetFrame(frame, astiav.NewBuffersinkFlags()); err != nil {
		if errors.Is(err, astiav.ErrEof) || errors.Is(err, astiav.ErrEagain) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("main: getting frame failed: %w", err)
	}

	timebase := filter.buffersinkContext.TimeBase()
	return frame, &timebase, nil
}

func (filter *videoFilter) OnEnd() error {
	if filter.bufferFrame != nil {
		filter.bufferFrame.Unref()
	}
	return nil
}

func (filter *videoFilter) Free() {
	if filter.bufferFrame != nil {
		filter.bufferFrame.Free()
		filter.bufferFrame = nil
	}

	if filter.filterGraph != nil {
		for _, f := range filter.filterGraph.Filters() {
			f.Free()
		}
		filter.filterGraph.Free()
		filter.filterGraph = nil
	}
	if filter.inputs != nil {
		filter.inputs.Free()
		filter.inputs = nil
	}
	if filter.outputs != nil {
		filter.outputs.Free()
		filter.outputs = nil
	}
	if filter.hardwareFramesContext != nil {
		filter.hardwareFramesContext.Free()
		filter.hardwareFramesContext = nil
	}
}

func (filter *videoFilter) transferData(srcFrame *astiav.Frame, dstFrame *astiav.Frame) (*astiav.Frame, error) {
	err := srcFrame.TransferHardwareData(dstFrame)
	if err != nil {
		return nil, err
	}
	dstFrame.SetPts(srcFrame.Pts())

	return dstFrame, nil
}
