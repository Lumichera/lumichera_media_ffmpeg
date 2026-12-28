package ffmpeg

import (
	"fmt"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

func MetaData[T wrapper.TransIO](inputPath T) (map[string]string, error) {

	codecGenerator := NewDefaultCodecGenerator("h264")
	mediaType := astiav.MediaTypeVideo
	file, err := wrapper.NewFile(inputPath, "", &mediaType, codecGenerator, 0, 0)
	if err != nil {
		fmt.Println("main: creating file failed: %w", err)
		return nil, err
	}
	defer file.Close()

	inputContext, err := file.OpenInputFile(nil, nil)
	if err != nil {
		fmt.Println("main: opening input file failed: %w", err)
		return nil, err
	}
	defer inputContext.CloseInput()

	metadata := inputContext.Context().Metadata()
	if metadata == nil {
		fmt.Println("main: getting metadata failed")
		return nil, nil
	}
	entries := metadata.GetEntries()
	metadataMap := make(map[string]string)
	for _, entry := range entries {
		metadataMap[entry.Key()] = entry.Value()
	}
	return metadataMap, nil
}
