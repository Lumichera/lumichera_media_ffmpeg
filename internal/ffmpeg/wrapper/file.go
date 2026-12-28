package wrapper

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unsafe"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
)

type IOHandler interface {
	io.ReadWriteSeeker
	io.Closer
	GetBufferSize() int
	GetFormatName() string
}

// SeekableIOHandler 允许自定义 IOHandler 显式声明自己是否支持回写/随机定位。
type SeekableIOHandler interface {
	Seekable() bool
}

type TransIO interface {
	~string | ~*IOHandler
}

type HardwareDeviceContext struct {
	hardwareDeviceType    astiav.HardwareDeviceType
	hardwareDeviceName    string
	hardwareDeviceContext *astiav.HardwareDeviceContext
}

func (h HardwareDeviceContext) Type() astiav.HardwareDeviceType {
	return h.hardwareDeviceType
}

func (h HardwareDeviceContext) DeviceName() string {
	return h.hardwareDeviceName
}

func (h HardwareDeviceContext) Context() *astiav.HardwareDeviceContext {
	return h.hardwareDeviceContext
}

func (h HardwareDeviceContext) DataPointer() unsafe.Pointer {
	if h.hardwareDeviceContext == nil {
		return nil
	}
	return h.hardwareDeviceContext.DataPointer()
}

func (h *HardwareDeviceContext) Create(hardwareDeviceType astiav.HardwareDeviceType) error {
	return h.CreateWithDevice(hardwareDeviceType, "")
}

// CreateWithDevice 按指定硬件类型和设备参数创建硬件设备上下文。
// device 为空或 "auto" 时传空串给 FFmpeg 走默认设备（绝不传 "auto"，VAAPI 会把非空串当作路径打开而失败）。
func (h *HardwareDeviceContext) CreateWithDevice(hardwareDeviceType astiav.HardwareDeviceType, device string) (err error) {
	if hardwareDeviceType == astiav.HardwareDeviceTypeNone {
		return errors.New("main: hardware device type is none")
	}
	if h.hardwareDeviceType != astiav.HardwareDeviceTypeNone {
		return errors.New("main: hardware device type already created")
	}

	normalizedDevice := strings.TrimSpace(device)
	if strings.EqualFold(normalizedDevice, "auto") {
		normalizedDevice = ""
	}
	if hardwareDeviceType == astiav.HardwareDeviceTypeVideoToolbox {
		normalizedDevice = ""
	}

	ctx, err := astiav.CreateHardwareDeviceContext(hardwareDeviceType, normalizedDevice, nil, 0)
	if err != nil {
		return fmt.Errorf("main: creating hardware device context (%v, device=%q) failed: %w", hardwareDeviceType, normalizedDevice, err)
	}
	h.hardwareDeviceType = hardwareDeviceType
	h.hardwareDeviceName = normalizedDevice
	h.hardwareDeviceContext = ctx
	return nil
}

func (h *HardwareDeviceContext) Free() {
	if h.hardwareDeviceContext != nil {
		h.hardwareDeviceContext.Free()
		h.hardwareDeviceContext = nil
	}
}

type FindCoderByID func(id astiav.CodecID) *astiav.Codec
type FindCoderByName func(string) *astiav.Codec

type CoderParams struct {
	CodecID         astiav.CodecID
	MediaType       astiav.MediaType
	FindCoderByID   FindCoderByID
	FindCoderByName FindCoderByName

	HardwareDeviceContext *HardwareDeviceContext
}

type CodecGenerator interface {
	EncoderGenerator(coder CoderParams) (bool, *astiav.Codec)
	DecoderGenerator(coder CoderParams) (bool, *astiav.Codec)
}

type File[T, U TransIO] struct {
	input  T
	output U

	seekToTime int
	duration   int

	codecGenerator CodecGenerator

	specifyMediaType *astiav.MediaType
}

func IsIONil(value any) (bool, error) {
	switch in := any(value).(type) {
	case string:
		if in == "" {
			return true, nil
		}
	case *IOHandler:
		if in == nil {
			return true, nil
		}
	default:
		return true, errors.New("input is not a string or an io handler")
	}
	return false, nil
}

func NewFile[T, U TransIO](input T, output U, specifyMediaType *astiav.MediaType, codecGenerator CodecGenerator, seekToTime, duration int) (*File[T, U], error) {

	if codecGenerator == nil {
		return nil, errors.New("codec generator is nil")
	}

	isNil, err := IsIONil(input)
	if err != nil {
		return nil, err
	}
	if isNil {
		return nil, errors.New("input is nil")
	}

	return &File[T, U]{
		input:            input,
		output:           output,
		specifyMediaType: specifyMediaType,
		codecGenerator:   codecGenerator,
		seekToTime:       seekToTime,
		duration:         duration,
	}, nil
}

func (f *File[T, U]) OpenInputFile(hardwareDevice *HardwareDeviceContext, options map[string]string) (inStreamContext *StreamContext, err error) {

	// Allocate input format context
	inputFormatContext := astiav.AllocFormatContext()
	if inputFormatContext == nil {
		err = errors.New("main: input format context is nil")
		return
	}

	var (
		isStringPath bool
		customIO     *astiav.IOContext
		inputOpened  bool
		codecs       map[int]*CodecWraper
	)

	// 任意错误路径统一释放已分配的解码器上下文、FormatContext 与自定义 IOContext。
	defer func() {
		if err == nil {
			return
		}
		for _, c := range codecs {
			if c != nil && c.codecContext != nil {
				c.codecContext.Free()
				c.codecContext = nil
			}
		}
		if inputOpened {
			inputFormatContext.CloseInput()
		}
		if customIO != nil {
			customIO.Free()
		}
		inputFormatContext.Free()
	}()

	switch input := any(f.input).(type) {
	case string:
		// Open input
		if err = inputFormatContext.OpenInput(input, nil, nil); err != nil {
			err = fmt.Errorf("main: opening input failed: %w", err)
			return
		}
		inputOpened = true
		isStringPath = true
	case *IOHandler:
		ioHandler := *input
		size := ioHandler.GetBufferSize()

		customIO, err = astiav.AllocIOContext(size, false, ioHandler.Read, ioHandler.Seek, ioHandler.Write)
		if err != nil {
			err = fmt.Errorf("main: allocating io context failed: %w", err)
			return
		}

		inputFormatContext.SetPb(customIO)
		inputFormatContext.SetFlags(inputFormatContext.Flags().Add(astiav.FormatContextFlagCustomIo))

		if err = inputFormatContext.OpenInput("", nil, nil); err != nil {
			err = fmt.Errorf("main: opening input failed: %w", err)
			return
		}
		inputOpened = true

	default:
		err = errors.New("main: input is not a string or an io handler")
		return
	}

	if f.specifyMediaType != nil {
		for _, stream := range inputFormatContext.Streams() {
			if stream.CodecParameters().MediaType() != *f.specifyMediaType {
				stream.SetDiscard(astiav.DiscardAll)
			}
		}
	}

	// Find stream info
	if err = inputFormatContext.FindStreamInfo(nil); err != nil {
		err = fmt.Errorf("main: finding stream info failed: %w", err)
		return
	}

	// 每种媒体类型只选取最佳一路流（避免多音轨/多视频流导致输出数组错位或互相串扰）。
	selectedStreams := make([]*astiav.Stream, 0, 2)
	selectedIndexes := make(map[int]bool, 2)
	selectBest := func(mt astiav.MediaType, related int) *astiav.Stream {
		if st, _, findErr := inputFormatContext.FindBestStream(mt, -1, related); findErr == nil && st != nil {
			return st
		}
		for _, st := range inputFormatContext.Streams() {
			if st.CodecParameters().MediaType() == mt {
				return st
			}
		}
		return nil
	}

	if f.specifyMediaType != nil {
		if st := selectBest(*f.specifyMediaType, -1); st != nil {
			selectedStreams = append(selectedStreams, st)
			selectedIndexes[st.Index()] = true
		}
	} else {
		videoIdx := -1
		if vs := selectBest(astiav.MediaTypeVideo, -1); vs != nil {
			selectedStreams = append(selectedStreams, vs)
			selectedIndexes[vs.Index()] = true
			videoIdx = vs.Index()
		}
		if as := selectBest(astiav.MediaTypeAudio, videoIdx); as != nil {
			selectedStreams = append(selectedStreams, as)
			selectedIndexes[as.Index()] = true
		}
	}

	// 丢弃未选中的流，减少不必要的解复用读取开销。
	for _, st := range inputFormatContext.Streams() {
		if !selectedIndexes[st.Index()] {
			st.SetDiscard(astiav.DiscardAll)
		}
	}

	codecs = make(map[int]*CodecWraper, len(selectedStreams))

	// Get decoder
	coder := CoderParams{
		HardwareDeviceContext: hardwareDevice,
		FindCoderByID:         astiav.FindDecoder,
		FindCoderByName:       astiav.FindDecoderByName,
	}

	// Loop through selected streams
	for _, is := range selectedStreams {

		index := is.Index()
		isCp := is.CodecParameters()
		mediaType := isCp.MediaType()
		timeBase := is.TimeBase()

		var deCodec *astiav.Codec
		var deCodecContext *astiav.CodecContext

		coder.CodecID = isCp.CodecID()
		coder.MediaType = mediaType

		useHardware := false
		useHardware, deCodec = f.codecGenerator.DecoderGenerator(coder)

		if deCodec == nil {
			err = fmt.Errorf("main: decoder is nil for codec %v", isCp.CodecID())
			return
		}

		if deCodecContext = astiav.AllocCodecContext(deCodec); deCodecContext == nil {
			err = errors.New("main: codec context is nil")
			return
		}

		// 若后续步骤失败，确保当前尚未加入 codecs 的 deCodecContext 也被释放。
		if err = isCp.ToCodecContext(deCodecContext); err != nil {
			deCodecContext.Free()
			err = fmt.Errorf("main: updating codec context failed: %w", err)
			return
		}
		if mediaType == astiav.MediaTypeVideo {
			deCodecContext.SetFramerate(inputFormatContext.GuessFrameRate(is, nil))
		}

		if useHardware {
			if hardwareDevice == nil || hardwareDevice.hardwareDeviceContext == nil {
				deCodecContext.Free()
				err = errors.New("main: specify hardware device type is none")
				return
			}

			hardwareFramesConstraints := hardwareDevice.hardwareDeviceContext.HardwareFramesConstraints()
			if hardwareFramesConstraints == nil {
				// 拿不到硬件约束时退回软件解码，并同步标记 useHardware=false。
				useHardware = false
			} else {
				hpfs := hardwareFramesConstraints.ValidHardwarePixelFormats()
				if len(hpfs) == 0 {
					hardwareFramesConstraints.Free()
					useHardware = false
				} else {
					targetPixFmt := hpfs[0]
					hardwareFramesConstraints.Free()
					deCodecContext.SetHardwareDeviceContext(hardwareDevice.hardwareDeviceContext)
					deCodecContext.SetPixelFormatCallback(func(pifs []astiav.PixelFormat) astiav.PixelFormat {
						for _, pif := range pifs {
							if pif == targetPixFmt {
								return pif
							}
						}
						return astiav.PixelFormatNone
					})
				}
			}
		}

		deCodecContext.SetTimeBase(timeBase)
		deCodecContext.SetPkTimeBase(timeBase)

		var dictionarys *astiav.Dictionary
		if options != nil {
			dictionarys = astiav.NewDictionary()
			if dictionarys != nil {
				for key, value := range options {
					dictionarys.Set(key, value, astiav.NewDictionaryFlags(0))
				}
			}
		}

		openErr := deCodecContext.Open(deCodec, dictionarys)
		if dictionarys != nil {
			dictionarys.Free()
		}
		if openErr != nil {
			deCodecContext.Free()
			if useHardware {
				err = utils.AnnotateHardwareError(openErr)
			} else {
				err = openErr
			}
			return
		}

		codecs[index] = &CodecWraper{
			stream:       is,
			useHardware:  useHardware,
			mediaType:    mediaType,
			codec:        deCodec,
			codecContext: deCodecContext,
			firstTime:    -1,
			lastTime:     -1,
		}
	}

	if len(codecs) == 0 {
		err = errors.New("main: no supported media stream found")
		return
	}

	// 只执行一次跳转：优先按视频流跳转到目标时间点之前的关键帧，纯音频则按 AV_TIME_BASE 跳转，
	// 随后统一冲刷所有解码器缓冲，避免逐流跳转导致最后生效的音频流把视频停在非关键帧上。
	if f.seekToTime > 0 {
		seekStreamIndex := -1
		seekPts := int64(f.seekToTime) * int64(astiav.TimeBase)
		for _, c := range codecs {
			if c.mediaType == astiav.MediaTypeVideo {
				seekStreamIndex = c.stream.Index()
				seekPts = astiav.Seconds2Pts(int64(f.seekToTime), c.stream.TimeBase())
				break
			}
		}
		if err = inputFormatContext.SeekFrame(seekStreamIndex, seekPts, astiav.NewSeekFlags(astiav.SeekFlagBackward)); err != nil {
			err = fmt.Errorf("seekToTime: seeking frame failed: %w", err)
			return
		}
		for _, c := range codecs {
			c.codecContext.FlushBuffers()
		}
	}

	inStreamContext = &StreamContext{
		isStringPath: isStringPath,
		context:      inputFormatContext,
		codecWarpers: codecs,
		options:      options,
	}

	return
}

func (f *File[T, U]) OpenOutputFile(hardwareDevice *HardwareDeviceContext, inStreamCntext StreamContext, startTimeZero bool, headerOutOptions map[string]string) (outStreamContext *StreamContext, err error) {

	var (
		outputName          = ""
		isStringPath        = false
		outputFormatContext *astiav.FormatContext
		ioContext           *astiav.IOContext
		outMetaData         *astiav.Dictionary
	)

	defer func() {
		if err == nil {
			return
		}
		if outMetaData != nil && (outputFormatContext == nil || outputFormatContext.Metadata() == nil) {
			outMetaData.Free()
		}
		if outputFormatContext != nil {
			outputFormatContext.Free()
		}
		if ioContext != nil {
			if isStringPath {
				_ = ioContext.Close()
			} else {
				ioContext.Free()
			}
		}
	}()

	switch output := any(f.output).(type) {
	case string:
		outputName = output
		outputFormatContext, err = astiav.AllocOutputFormatContext(nil, "", outputName)
		if err != nil {
			err = fmt.Errorf("main: allocating output format context failed: %w", err)
			return
		}
		if !outputFormatContext.OutputFormat().Flags().Has(astiav.IOFormatFlagNofile) {
			if ioContext, err = astiav.OpenIOContext(outputName, astiav.NewIOContextFlags(astiav.IOContextFlagWrite), nil, nil); err != nil {
				err = fmt.Errorf("main: opening io context failed: %w", err)
				return
			}
			outputFormatContext.SetPb(ioContext)
		}
		isStringPath = true
	case *IOHandler:
		ioHandler := *output

		outputFormatContext, err = astiav.AllocOutputFormatContext(nil, ioHandler.GetFormatName(), "")
		if err != nil {
			err = fmt.Errorf("main: allocating output format context failed: %w", err)
			return
		}

		size := ioHandler.GetBufferSize()

		var seekFn astiav.IOContextSeekFunc = ioHandler.Seek
		if s, ok := ioHandler.(SeekableIOHandler); ok && !s.Seekable() {
			seekFn = nil
		}

		ioContext, err = astiav.AllocIOContext(size, true, ioHandler.Read, seekFn, ioHandler.Write)
		if err != nil {
			err = fmt.Errorf("main: allocating io context failed: %w", err)
			return
		}

		outputFormatContext.SetPb(ioContext)
		outputFormatContext.SetFlags(outputFormatContext.Flags().Add(astiav.FormatContextFlagCustomIo))
	default:
		err = errors.New("main: output is nil")
		return
	}

	codecs := make(map[int]*CodecWraper, inStreamCntext.Count())

	coderParams := CoderParams{
		HardwareDeviceContext: hardwareDevice,
		FindCoderByID:         astiav.FindEncoder,
		FindCoderByName:       astiav.FindEncoderByName,
	}

	// 按“视频在前、音频在后”的稳定顺序创建输出流，每种媒体类型最多一路，
	// 使用 FFmpeg 分配的连续流索引（0, 1, ...），避免纯音频越界或多音轨空指针 panic。
	var ordered []*CodecWraper
	if vc := inStreamCntext.FindCodecContext(astiav.MediaTypeVideo); vc != nil {
		ordered = append(ordered, vc)
	}
	if ac := inStreamCntext.FindCodecContext(astiav.MediaTypeAudio); ac != nil {
		ordered = append(ordered, ac)
	}

	for _, c := range ordered {
		mediaType := c.MediaType()
		coderParams.MediaType = mediaType
		useHardware, encodec := f.codecGenerator.EncoderGenerator(coderParams)
		if encodec == nil {
			err = fmt.Errorf("main: encoder is nil for media type %v", mediaType)
			return
		}

		stream := outputFormatContext.NewStream(encodec)
		if stream == nil {
			err = errors.New("main: output stream is nil")
			return
		}

		index := stream.Index()
		codecs[index] = &CodecWraper{
			stream:      stream,
			codec:       encodec,
			useHardware: useHardware,
			mediaType:   mediaType,
			firstTime:   -1,
			lastTime:    -1,
		}
	}

	if len(codecs) == 0 {
		err = errors.New("main: codecs is empty")
		return
	}

	outMetaData = astiav.NewDictionary()
	if inStreamCntext.context.Metadata() != nil {
		err = inStreamCntext.context.Metadata().Copy(outMetaData, astiav.NewDictionaryFlags(astiav.DictionaryFlagIgnoreSuffix))
		if err != nil {
			err = fmt.Errorf("main: copying metadata failed: %w", err)
			return
		}
	}

	if f.seekToTime > 0 && !startTimeZero && headerOutOptions != nil {
		for _, vc := range codecs {
			if vc.mediaType == astiav.MediaTypeVideo && vc.codec != nil {
				if codecId := vc.codec.ID(); codecId == astiav.CodecIDVp9 || codecId == astiav.CodecIDVp8 {
					timeBase := vc.stream.TimeBase()
					pts := astiav.Seconds2Pts(int64(f.seekToTime), timeBase)
					headerOutOptions["output_ts_offset"] = fmt.Sprintf("%d", -pts)
				}
				break
			}
		}
	}

	outputFormatContext.SetMetadata(outMetaData)
	outStreamContext = &StreamContext{
		isStringPath:  isStringPath,
		startTimeZero: startTimeZero,
		context:       outputFormatContext,
		codecWarpers:  codecs,
		options:       headerOutOptions,
	}

	return
}

func (f *File[T, U]) GetDuration() (duration float64, err error) {

	// Allocate input format context
	inputFormatContext := astiav.AllocFormatContext()
	if inputFormatContext == nil {
		err = errors.New("main: input format context is nil")
		return
	}

	defer inputFormatContext.CloseInput()
	defer inputFormatContext.Free()

	switch input := any(f.input).(type) {
	case string:
		// Open input
		if err = inputFormatContext.OpenInput(input, nil, nil); err != nil {
			err = fmt.Errorf("main: opening input failed: %w", err)
			return
		}
	case *IOHandler:
		// Open input
		var ic *astiav.IOContext

		ioHandler := *input
		size := ioHandler.GetBufferSize()

		if ic, err = astiav.AllocIOContext(size, false, ioHandler.Read, ioHandler.Seek, ioHandler.Write); err != nil {
			fmt.Println("main: allocating io context failed: %w", err)
			return
		}
		defer ic.Free()

		inputFormatContext.SetPb(ic)
		inputFormatContext.SetFlags(inputFormatContext.Flags().Add(astiav.FormatContextFlagCustomIo))

		if err = inputFormatContext.OpenInput("", nil, nil); err != nil {
			err = fmt.Errorf("main: opening input failed: %w", err)
			return
		}
	default:
		err = errors.New("main: input is not a string or an io handler")
		return
	}

	// Find stream info
	if err = inputFormatContext.FindStreamInfo(nil); err != nil {
		fmt.Println("main: finding stream info failed: ", err)
		return
	}

	duration = float64(inputFormatContext.Duration()) / float64(astiav.TimeBase)

	return
}

// RewindInput 把输入读指针拨回开头，供硬件失败后整段重开软件解码使用。
func (f *File[T, U]) RewindInput() error {
	switch input := any(f.input).(type) {
	case string:
		return nil
	case *IOHandler:
		if input == nil || *input == nil {
			return errors.New("input is nil")
		}
		_, err := (*input).Seek(0, io.SeekStart)
		return err
	default:
		return errors.New("input is not a string or an io handler")
	}
}

func (f *File[T, U]) Close() error {

	switch input := any(f.input).(type) {
	case string:
		break
	case *IOHandler:
		ioHandler := *input
		ioHandler.Close()
	default:
		return errors.New("main: input is not a string or an io handler")
	}

	switch output := any(f.output).(type) {
	case string:
		break
	case *IOHandler:
		ioHandler := *output
		ioHandler.Close()
	default:
		return errors.New("main: output is not a string or an io handler")
	}

	return nil

}
