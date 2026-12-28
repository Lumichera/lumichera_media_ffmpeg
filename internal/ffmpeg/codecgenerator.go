package ffmpeg

import (
	"fmt"
	"strings"
	"sync"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/ffmpeg/wrapper"
)

type DefaultCodecGenerator struct {
	EncoderName *string

	mu            sync.Mutex
	usedHWDecoder bool
	usedHWEncoder bool
}

func NewDefaultCodecGenerator(encoderName string) *DefaultCodecGenerator {
	return &DefaultCodecGenerator{
		EncoderName: &encoderName,
	}
}

// UsedHWDecoder 报告本次会话中视频解码器是否实际命中了硬件解码路径。
func (cg *DefaultCodecGenerator) UsedHWDecoder() bool {
	if cg == nil {
		return false
	}
	cg.mu.Lock()
	defer cg.mu.Unlock()
	return cg.usedHWDecoder
}

// UsedHWEncoder 报告本次会话中视频编码器是否实际命中了硬件编码路径。
func (cg *DefaultCodecGenerator) UsedHWEncoder() bool {
	if cg == nil {
		return false
	}
	cg.mu.Lock()
	defer cg.mu.Unlock()
	return cg.usedHWEncoder
}

// normalizeCodecName 把外部使用的别名统一成 FFmpeg 的标准编解码器名，
// 否则拼出来的会是 h265_qsv 这种并不存在的名字（正确的是 hevc_qsv）。
func normalizeCodecName(name string) string {
	switch strings.ToLower(name) {
	case "h265", "x265":
		return "hevc"
	case "x264":
		return "h264"
	}
	return strings.ToLower(name)
}

// hardwareEncoderSuffix 返回硬件设备类型对应的编码器族后缀。
func hardwareEncoderSuffix(deviceType astiav.HardwareDeviceType) string {
	switch deviceType {
	case astiav.HardwareDeviceTypeQSV:
		return "qsv"
	case astiav.HardwareDeviceTypeCUDA:
		return "nvenc"
	case astiav.HardwareDeviceTypeVAAPI:
		return "vaapi"
	case astiav.HardwareDeviceTypeVideoToolbox:
		return "videotoolbox"
	case astiav.HardwareDeviceTypeMediaCodec:
		return "mediacodec"
	case astiav.HardwareDeviceTypeD3D11VA, astiav.HardwareDeviceTypeDXVA2:
		return "amf"
	}
	return ""
}

// hardwareDecoderName 返回专用硬件解码器名。返回空串表示该设备类型没有独立解码器，
// 需要走 hwaccel 通道，也就是用普通解码器配合硬件设备上下文和 get_format 回调。
func hardwareDecoderName(deviceType astiav.HardwareDeviceType, codecName string) string {
	switch deviceType {
	case astiav.HardwareDeviceTypeQSV:
		return codecName + "_qsv"
	case astiav.HardwareDeviceTypeCUDA:
		return codecName + "_cuvid"
	}
	return ""
}

// supportsHWAccelDecode 报告该设备类型能否通过 hwaccel 通道解码。
func supportsHWAccelDecode(deviceType astiav.HardwareDeviceType) bool {
	switch deviceType {
	case astiav.HardwareDeviceTypeVAAPI,
		astiav.HardwareDeviceTypeVideoToolbox,
		astiav.HardwareDeviceTypeD3D11VA,
		astiav.HardwareDeviceTypeDXVA2,
		astiav.HardwareDeviceTypeMediaCodec:
		return true
	}
	return false
}

// softwareVideoEncoder 按优先级挑选软件视频编码器，用于没有硬件加速
// 或硬件编码器缺失时的回退。
func softwareVideoEncoder(coder wrapper.CoderParams, encoderName string) *astiav.Codec {
	var candidates []string
	switch encoderName {
	case "h264":
		candidates = []string{"libopenh264", "libx264"}
	case "hevc":
		candidates = []string{"libkvazaar", "libx265"}
	case "vp9":
		candidates = []string{"libvpx-vp9"}
	}
	candidates = append(candidates, encoderName)

	for _, name := range candidates {
		if codec := coder.FindCoderByName(name); codec != nil {
			return codec
		}
	}
	return nil
}

func (cg *DefaultCodecGenerator) EncoderGenerator(coder wrapper.CoderParams) (bool, *astiav.Codec) {
	if cg.EncoderName == nil {
		return false, nil
	}

	encoderName := normalizeCodecName(*cg.EncoderName)
	hardwareDevice := coder.HardwareDeviceContext

	switch coder.MediaType {
	case astiav.MediaTypeVideo:
		if hardwareDevice != nil {
			if suffix := hardwareEncoderSuffix(hardwareDevice.Type()); suffix != "" {
				if codec := coder.FindCoderByName(encoderName + "_" + suffix); codec != nil {
					cg.mu.Lock()
					cg.usedHWEncoder = true
					cg.mu.Unlock()
					return true, codec
				}
				fmt.Printf("编码器 %s_%s 不可用，回退软件编码\n", encoderName, suffix)
			}
		}
		cg.mu.Lock()
		cg.usedHWEncoder = false
		cg.mu.Unlock()
		return false, softwareVideoEncoder(coder, encoderName)

	case astiav.MediaTypeAudio:
		if encoderName == "vp9" {
			return false, coder.FindCoderByName("libopus")
		}
		return false, coder.FindCoderByName("aac")
	}
	return false, nil
}

func (cg *DefaultCodecGenerator) DecoderGenerator(coder wrapper.CoderParams) (bool, *astiav.Codec) {
	id := coder.CodecID
	hardwareDevice := coder.HardwareDeviceContext

	switch id.MediaType() {
	case astiav.MediaTypeVideo:
		codecName := normalizeCodecName(id.Name())

		if hardwareDevice != nil {
			deviceType := hardwareDevice.Type()
			if name := hardwareDecoderName(deviceType, codecName); name != "" {
				if codec := coder.FindCoderByName(name); codec != nil {
					cg.mu.Lock()
					cg.usedHWDecoder = true
					cg.mu.Unlock()
					return true, codec
				}
				fmt.Printf("解码器 %s 不可用，回退软件解码\n", name)
			} else if supportsHWAccelDecode(deviceType) {
				if codec := coder.FindCoderByName(codecName); codec != nil {
					cg.mu.Lock()
					cg.usedHWDecoder = true
					cg.mu.Unlock()
					return true, codec
				}
			}
		}

		cg.mu.Lock()
		cg.usedHWDecoder = false
		cg.mu.Unlock()
		if codec := coder.FindCoderByName(codecName); codec != nil {
			return false, codec
		}
		return false, coder.FindCoderByID(id)

	case astiav.MediaTypeAudio:
		return false, coder.FindCoderByID(id)
	}
	return false, nil
}
