package ffmpeg

import (
	"errors"
	"fmt"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

func HTMLCodecs[T wrapper.TransIO](inputPath T) (video string, audio string, err error) {

	codecGen := NewDefaultCodecGenerator("h264")
	file, err := wrapper.NewFile(inputPath, "", nil, codecGen, 0, 0)
	if err != nil {
		return "", "", fmt.Errorf("main: creating file failed: %w", err)
	}
	defer file.Close()

	inputContext, err := file.OpenInputFile(nil, nil)
	if err != nil {
		return "", "", fmt.Errorf("main: opening input file failed: %w", err)
	}
	defer inputContext.CloseInput()

	videoCodecs, audioCodecs := inputContext.HtmlCodecs()
	return videoCodecs, audioCodecs, nil
}

func GetCodecIDs(inputPath string) (codecIds []astiav.CodecID, err error) {

	if inputPath == "" {
		return nil, errors.New("input path is empty")
	}

	var inputFormatContext *astiav.FormatContext

	// Allocate input format context
	if inputFormatContext = astiav.AllocFormatContext(); inputFormatContext == nil {
		err = errors.New("main: input format context is nil")
		return
	}
	defer inputFormatContext.Free()

	// Open input
	if err = inputFormatContext.OpenInput(inputPath, nil, nil); err != nil {
		err = fmt.Errorf("main: opening input failed: %w", err)
		return
	}
	defer inputFormatContext.CloseInput()

	// Find stream info
	if err = inputFormatContext.FindStreamInfo(nil); err != nil {
		err = fmt.Errorf("main: finding stream info failed: %w", err)
		return
	}

	streams := inputFormatContext.Streams()
	codecIds = make([]astiav.CodecID, len(streams))

	for index, is := range streams {
		codecIds[index] = is.CodecParameters().CodecID()
	}

	return
}

func GetVideoCodecID(inputPath string) (codecId astiav.CodecID, err error) {

	if inputPath == "" {
		return 0, errors.New("input path is empty")
	}

	var inputFormatContext *astiav.FormatContext

	// Allocate input format context
	if inputFormatContext = astiav.AllocFormatContext(); inputFormatContext == nil {
		err = errors.New("main: input format context is nil")
		return
	}
	defer inputFormatContext.Free()

	// Open input
	if err = inputFormatContext.OpenInput(inputPath, nil, nil); err != nil {
		err = fmt.Errorf("main: opening input failed: %w", err)
		return
	}
	defer inputFormatContext.CloseInput()

	// Find stream info
	if err = inputFormatContext.FindStreamInfo(nil); err != nil {
		err = fmt.Errorf("main: finding stream info failed: %w", err)
		return
	}

	streams := inputFormatContext.Streams()
	for _, is := range streams {
		if is.CodecParameters().MediaType() == astiav.MediaTypeVideo {
			codecId = is.CodecParameters().CodecID()
			break
		}
	}

	return
}

func GetAudioCodecID(inputPath string) (codecId astiav.CodecID, err error) {

	if inputPath == "" {
		return 0, errors.New("input path is empty")
	}

	var inputFormatContext *astiav.FormatContext

	// Allocate input format context
	if inputFormatContext = astiav.AllocFormatContext(); inputFormatContext == nil {
		err = errors.New("main: input format context is nil")
		return
	}
	defer inputFormatContext.Free()

	// Open input
	if err = inputFormatContext.OpenInput(inputPath, nil, nil); err != nil {
		err = fmt.Errorf("main: opening input failed: %w", err)
		return
	}
	defer inputFormatContext.CloseInput()

	// Find stream info
	if err = inputFormatContext.FindStreamInfo(nil); err != nil {
		err = fmt.Errorf("main: finding stream info failed: %w", err)
		return
	}

	streams := inputFormatContext.Streams()
	for _, is := range streams {
		if is.CodecParameters().MediaType() == astiav.MediaTypeAudio {
			codecId = is.CodecParameters().CodecID()
			break
		}
	}

	return
}
