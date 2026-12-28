package imagecoder

import (
	"image"
	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
)

type ImageContext struct {
	swsCtx *astiav.SoftwareScaleContext
}

func newImageContext(fromFrame *astiav.Frame, toFrame *astiav.Frame) (*ImageContext, error) {

	swsCtx, err := astiav.CreateSoftwareScaleContext(fromFrame.Width(), fromFrame.Height(), fromFrame.PixelFormat(), toFrame.Width(), toFrame.Height(), toFrame.PixelFormat(), astiav.SoftwareScaleContextFlags(astiav.SoftwareScaleContextFlagBilinear))
	if err != nil {
		return nil, err
	}
	return &ImageContext{
		swsCtx: swsCtx,
	}, nil
}

func (t *ImageContext) ScaleFrame(fromFrame *astiav.Frame, toFrame *astiav.Frame) (image.Image, error) {

	if err := t.swsCtx.ScaleFrame(fromFrame, toFrame); err != nil {
		return nil, err
	}
	img, err := toFrame.Data().GuessImageFormat()
	if err != nil {
		return nil, err
	}
	if err := toFrame.Data().ToImage(img); err != nil {
		return nil, err
	}
	return img, nil
}

func (t *ImageContext) Free() {
	if t.swsCtx != nil {
		t.swsCtx.Free()
	}
}
