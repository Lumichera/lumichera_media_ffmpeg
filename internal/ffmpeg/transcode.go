package ffmpeg

import (
	"errors"
	"fmt"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/transcoder"
	"lumichera_media_ffmpeg/internal/ffmpeg/utils"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

type EncoderConfig struct {
	EncoderName    string
	EncoderOptions map[string]string
}

type IOConfig[T, U wrapper.TransIO] struct {
	input  T
	output U
}

type TypeConfig struct {
	mediaType          *astiav.MediaType
	hardwareDeviceType *astiav.HardwareDeviceType
}

type TranscodeHelper[T, U wrapper.TransIO] struct {
	typeConfig    *TypeConfig
	encoderConfig EncoderConfig
	ioConfig      IOConfig[T, U]
}

func NewTranscodeHelper[T, U wrapper.TransIO](ioConfig IOConfig[T, U], encoderConfig EncoderConfig, typeConfig *TypeConfig) (*TranscodeHelper[T, U], error) {

	isNil, err := wrapper.IsIONil(ioConfig.input)
	if err != nil {
		return nil, err
	}
	if isNil {
		return nil, errors.New("input is nil")
	}

	isNil, err = wrapper.IsIONil(ioConfig.output)
	if err != nil {
		return nil, err
	}
	if isNil {
		return nil, errors.New("output is nil")
	}

	if encoderConfig.EncoderName == "" {
		return nil, errors.New("encoder name is empty")
	}

	th := &TranscodeHelper[T, U]{
		typeConfig:    typeConfig,
		ioConfig:      ioConfig,
		encoderConfig: encoderConfig,
	}
	return th, nil
}

/**
ffmpeg -i C:\Users\Mazel\Desktop\VID_20250427_200520.mp4 -c:v libvpx-vp9 -crf 30 -b:v 0 -c:a libopus -b:a 128k -f segment -segment_time 10 -segment_format webm -segment_list playlist.m3u8 -reset_timestamps 1 C:\Users\Mazel\Desktop\test\%03d.webm
*/

func (th *TranscodeHelper[T, U]) RunCorRotation(codecGenerator wrapper.CodecGenerator) error {

	if codecGenerator == nil {
		codecGenerator = NewDefaultCodecGenerator(th.encoderConfig.EncoderName)
	}

	var mediaType *astiav.MediaType
	var hardwareDeviceType *astiav.HardwareDeviceType

	if th.typeConfig != nil {
		mediaType = th.typeConfig.mediaType
		hardwareDeviceType = th.typeConfig.hardwareDeviceType
	}

	file, err := wrapper.NewFile(th.ioConfig.input, th.ioConfig.output, mediaType, codecGenerator, 0, 0)
	if err != nil {
		fmt.Println("main: creating file failed: %w", err)
		return err
	}
	defer file.Close()

	var filterName string
	var videoFilter transcoder.FrameHandlerContext

	var hardwareDeviceContext *wrapper.HardwareDeviceContext = nil
	if hardwareDeviceType != nil && *hardwareDeviceType != astiav.HardwareDeviceTypeNone {
		hardwareDeviceContext = &wrapper.HardwareDeviceContext{}
		err := hardwareDeviceContext.Create(*hardwareDeviceType)
		if err != nil {
			fmt.Println("main: creating hardware device context failed: %w", err)
			return err
		}
		defer hardwareDeviceContext.Free()

		filterName = utils.GetHardwareFilterName(*hardwareDeviceType)
	}

	inputContext, err := file.OpenInputFile(hardwareDeviceContext, nil)
	if err != nil {
		fmt.Println("main: opening input file failed: %w", err)
		return err
	}
	defer inputContext.CloseInput()

	// Open output file
	outputContext, err := file.OpenOutputFile(hardwareDeviceContext, *inputContext, false, nil)
	if err != nil {
		fmt.Println("main: opening output file failed: %w", err)
		return err
	}
	defer outputContext.CloseOutput()

	rotationAngle, err := inputContext.Rotation()
	if err != nil {
		fmt.Println("main: getting rotation angle failed: %w", err)
		return err
	}

	if rotationAngle != float64(0) {
		filterContent := utils.GetRotationFilterContent(rotationAngle)
		if filterContent != "" {
			if filterName != "" {
				videoFilter = transcoder.NewVideoFilter(fmt.Sprintf("%s=%s;", filterName, filterContent))
			} else {
				videoFilter = transcoder.NewVideoFilter(filterContent + ";")
			}
			defer videoFilter.Free()
		}
	}

	frameHandlerContexts := make(map[astiav.MediaType]transcoder.FrameHandlerContext)
	audioResampler := transcoder.NewResamplerAudioContext()

	if audioResampler != nil {
		frameHandlerContexts[astiav.MediaTypeAudio] = audioResampler
		defer audioResampler.Free()

		fmt.Println("audioResampler:", audioResampler)
	}

	if videoFilter != nil {
		frameHandlerContexts[astiav.MediaTypeVideo] = videoFilter

		fmt.Println("videoFilter:", videoFilter)
	}

	t := transcoder.TranscodeContext{
		MaxBFrames: 0,

		InStreamContext:  inputContext,
		OutStreamContext: outputContext,

		FrameHandlerContexts: frameHandlerContexts,
		VideoEncoderOptions:  th.encoderConfig.EncoderOptions,
	}
	return t.Transcoding(hardwareDeviceContext, 0, 0)
}
