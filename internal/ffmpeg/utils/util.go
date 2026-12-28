package utils

import (
	"errors"
	"flag"
	"io"
	"log"
	"math"
	"os"
	"strings"
	"sync"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	"lumichera_media_ffmpeg/internal/sdk/core/gpudetect"
)

var activeLogOnce sync.Once

// ActiveLog 进程生命周期内只注册一次全局 av_log 回调，避免并发覆写竞态。
func ActiveLog() {
	activeLogOnce.Do(func() {
		astiav.SetLogLevel(astiav.LogLevelWarning)
		astiav.SetLogCallback(func(c astiav.Classer, l astiav.LogLevel, format, msg string) {
			trimmed := strings.TrimSpace(msg)
			noteHardwareOOMFromClasser(c, trimmed)
			if l <= astiav.LogLevelWarning && trimmed != "" {
				log.Printf("ffmpeg log: %s - level: %d\n", trimmed, l)
			}
		})
	})
}

func ParseStringPath(inputPath, outputPath string) (*string, *string, error) {
	fs := flag.NewFlagSet("ffmpeg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	input := fs.String("i", inputPath, "the input path")
	output := fs.String("o", outputPath, "the output path")
	if len(os.Args) > 1 {
		_ = fs.Parse(os.Args[1:])
	}

	if *input == "" || *output == "" {
		return nil, nil, errors.New("usage: <binary path> -i <input path> -o <output path>")
	}

	return input, output, nil
}

func ParseDuration(framerate, avgframerate, streamTimeBase astiav.Rational) int64 {
	if framerate.Den() > 0 && framerate.Num() > 0 {
		return astiav.RescaleQ(1, astiav.NewRational(framerate.Den(), framerate.Num()), streamTimeBase)
	} else if avgframerate.Den() > 0 && avgframerate.Num() > 0 {
		return astiav.RescaleQ(1, astiav.NewRational(avgframerate.Den(), avgframerate.Num()), streamTimeBase)
	}
	return 1
}

// GPUVendor 表示显卡厂商（统一定义位于 internal/sdk/core/gpudetect）。
type GPUVendor = gpudetect.GPUVendor

const (
	GPUVendorNVIDIA = gpudetect.GPUVendorNVIDIA
	GPUVendorAMD    = gpudetect.GPUVendorAMD
	GPUVendorIntel  = gpudetect.GPUVendorIntel
	GPUVendorApple  = gpudetect.GPUVendorApple
)

// GetSystemHardwareDevices 返回“厂商 -> 该厂商可用的 FFmpeg 硬件设备类型名”。
func GetSystemHardwareDevices() map[string][]string {
	return gpudetect.GetSystemHardwareDevices()
}

// GetSupportedHardwareDeviceTypes 按优先级返回可用的硬件设备类型，排在前面的更优
// （独显优先于核显）。返回 nil 表示应当退回软件转码。
func GetSupportedHardwareDeviceTypes() []astiav.HardwareDeviceType {
	names := gpudetect.GetCandidateHardwareDeviceNames()
	types := make([]astiav.HardwareDeviceType, 0, len(names))
	for _, name := range names {
		if deviceType := astiav.FindHardwareDeviceTypeByName(name); deviceType != astiav.HardwareDeviceTypeNone {
			types = append(types, deviceType)
		}
	}
	if len(types) == 0 {
		return nil
	}
	return types
}

func GetHardwareFilterName(hardwareDevice astiav.HardwareDeviceType) (filterName string) {
	switch hardwareDevice {
	case astiav.HardwareDeviceTypeQSV:
		filterName = "vpp_qsv"
	}
	return
}

// NormalizeRotationDegrees 将显示矩阵角度按 ±1° 容差归一化为 0 / 90 / 180 / 270（顺时针角度）。
func NormalizeRotationDegrees(rotationAngle float64) int {
	if math.IsNaN(rotationAngle) || math.IsInf(rotationAngle, 0) {
		return 0
	}
	norm := math.Mod(rotationAngle, 360)
	if norm < 0 {
		norm += 360
	}
	for _, target := range []float64{0, 90, 180, 270, 360} {
		if math.Abs(norm-target) <= 1.0 {
			if target == 360 {
				return 0
			}
			return int(target)
		}
	}
	return 0
}

func GetRotationFilterContent(rotationAngle float64) (filterContent string) {
	switch NormalizeRotationDegrees(rotationAngle) {
	case 90:
		filterContent = "transpose=clock"
	case 180:
		filterContent = "transpose=clock,transpose=clock"
	case 270:
		filterContent = "transpose=cclock"
	}
	return
}

// BitRateMbps 将整数 Mbps 换算为 bit/s。
func BitRateMbps(num int) int64 {
	return int64(num) * 1000 * 1000
}

// BitRateKbps 将整数 kbps 换算为 bit/s。
func BitRateKbps(num int) int64 {
	return int64(num) * 1000
}
