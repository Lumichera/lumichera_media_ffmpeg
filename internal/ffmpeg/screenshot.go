package ffmpeg

import "lumichera_media_ffmpeg/internal/ffmpeg/wrapper"

type Screenshot[T wrapper.TransIO] struct {
	input T
	path  string
}

func NewScreenshot[T wrapper.TransIO](input T, path string) *Screenshot[T] {
	return &Screenshot[T]{input: input, path: path}
}

func (s *Screenshot[T]) Run() error {

	return nil
}
