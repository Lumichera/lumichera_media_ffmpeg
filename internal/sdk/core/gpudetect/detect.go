package gpudetect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"lumichera_media_ffmpeg/internal/sdk/utils/proc"
)

// probeTimeout 限制单次探测命令的执行时间。nvidia-smi 在显卡处于低功耗状态时
// 唤醒会比较慢，所以留得比较宽松。
const probeTimeout = 15 * time.Second

// GPUVendor 表示显卡厂商。
type GPUVendor string

const (
	GPUVendorNVIDIA GPUVendor = "nvidia"
	GPUVendorAMD    GPUVendor = "amd"
	GPUVendorIntel  GPUVendor = "intel"
	GPUVendorApple  GPUVendor = "apple"
)

// vendorPriority 决定多显卡共存时的选用顺序：独显优先于核显。
var vendorPriority = []GPUVendor{
	GPUVendorNVIDIA,
	GPUVendorAMD,
	GPUVendorApple,
	GPUVendorIntel,
}

// vendorKeywords 用于从显卡型号串识别厂商，按顺序匹配，先命中者生效。
// 没有任何特征词命中的适配器会被直接忽略，这样虚拟显示器不会被误当成可用 GPU。
var vendorKeywords = []struct {
	vendor   GPUVendor
	keywords []string
}{
	{GPUVendorNVIDIA, []string{"nvidia", "geforce", "quadro", "tesla", "titan"}},
	{GPUVendorAMD, []string{"advanced micro devices", "amd", "ati technologies", "radeon", "firepro"}},
	{GPUVendorApple, []string{"apple"}},
	{GPUVendorIntel, []string{"intel", "iris", "hd graphics"}},
}

// MatchGPUVendor 从设备名称或厂商字符串识别显卡厂商。
func MatchGPUVendor(name string) (GPUVendor, bool) {
	lower := strings.ToLower(name)
	for _, entry := range vendorKeywords {
		for _, keyword := range entry.keywords {
			if strings.Contains(lower, keyword) {
				return entry.vendor, true
			}
		}
	}
	return "", false
}

// HardwareDeviceNames 返回指定平台上该厂商可用的 FFmpeg 硬件设备类型名，按优先级排列。
func HardwareDeviceNames(goos string, vendor GPUVendor) []string {
	switch goos {
	case "windows":
		switch vendor {
		case GPUVendorNVIDIA:
			return []string{"cuda"}
		case GPUVendorAMD:
			return []string{"d3d11va", "dxva2"}
		case GPUVendorIntel:
			return []string{"qsv"}
		}
	case "linux":
		switch vendor {
		case GPUVendorNVIDIA:
			return []string{"cuda"}
		case GPUVendorAMD:
			return []string{"vaapi"}
		case GPUVendorIntel:
			return []string{"qsv", "vaapi"}
		}
	case "darwin":
		return []string{"videotoolbox"}
	case "android":
		return []string{"mediacodec"}
	}
	return nil
}

// runCommand executes a command and returns its stdout output as a string.
func runCommand(name string, arg ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, arg...)
	proc.HideWindow(cmd)

	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("command %s timed out after %s", name, probeTimeout)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("command %s failed: %s, stderr: %s", name, exitErr, stderr.String())
		}
		return "", fmt.Errorf("failed to run command %s: %v, stderr: %s", name, err, stderr.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// splitNonEmptyLines 按行切分并去掉空行，同时兼容 CRLF。
func splitNonEmptyLines(s string) []string {
	var lines []string
	scanner := bufio.NewScanner(strings.NewReader(s))
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

type gpuProbe struct {
	name string
	run  func() []string
}

func firstNonEmpty(probes []gpuProbe) []string {
	for _, probe := range probes {
		if names := probe.run(); len(names) > 0 {
			return names
		}
		log.Printf("gpu: 探测方式 %s 未返回结果", probe.name)
	}
	return nil
}

func probeNvidiaSMI() []string {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil
	}
	out, err := runCommand("nvidia-smi", "--query-gpu=name", "--format=csv,noheader,nounits")
	if err != nil {
		log.Printf("gpu: nvidia-smi 查询失败: %v", err)
		return nil
	}
	return splitNonEmptyLines(out)
}

func probeROCmSMI() []string {
	if _, err := exec.LookPath("rocm-smi"); err != nil {
		return nil
	}

	if out, err := runCommand("rocm-smi", "--showproductname", "--json"); err == nil && out != "" {
		var cards map[string]map[string]string
		if json.Unmarshal([]byte(out), &cards) == nil {
			var names []string
			for _, card := range cards {
				for _, key := range []string{"Card series", "Card model", "Card vendor"} {
					value := strings.TrimSpace(card[key])
					if value != "" && !strings.EqualFold(value, "undefined") {
						names = append(names, value)
						break
					}
				}
			}
			if len(names) > 0 {
				return names
			}
		}
	}

	out, err := runCommand("rocm-smi", "--showproductname")
	if err != nil {
		log.Printf("gpu: rocm-smi 查询失败: %v", err)
		return nil
	}

	var names []string
	for _, line := range splitNonEmptyLines(out) {
		if !strings.HasPrefix(line, "Card series") && !strings.HasPrefix(line, "Card vendor") {
			continue
		}
		_, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if value = strings.TrimSpace(value); value != "" && !strings.EqualFold(value, "undefined") {
			names = append(names, value)
		}
	}
	if len(names) == 0 {
		names = append(names, string(GPUVendorAMD))
	}
	return names
}

var pciVendorIDs = map[string]GPUVendor{
	"0x10de": GPUVendorNVIDIA,
	"0x1002": GPUVendorAMD,
	"0x1022": GPUVendorAMD,
	"0x8086": GPUVendorIntel,
}

func probeDRMSysfs() []string {
	entries, err := filepath.Glob("/sys/class/drm/card*/device/vendor")
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		data, err := os.ReadFile(entry)
		if err != nil {
			continue
		}
		if vendor, ok := pciVendorIDs[strings.ToLower(strings.TrimSpace(string(data)))]; ok {
			names = append(names, string(vendor))
		}
	}
	return names
}

func probeLspci() []string {
	if _, err := exec.LookPath("lspci"); err != nil {
		return nil
	}
	out, err := runCommand("lspci")
	if err != nil {
		log.Printf("gpu: lspci 查询失败: %v", err)
		return nil
	}

	var names []string
	for _, line := range splitNonEmptyLines(out) {
		if !strings.Contains(line, "VGA compatible controller") &&
			!strings.Contains(line, "3D controller") &&
			!strings.Contains(line, "Display controller") {
			continue
		}
		_, name, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if index := strings.LastIndex(name, "(rev "); index != -1 {
			name = strings.TrimSpace(name[:index])
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func windowsAdapterProbes() []gpuProbe {
	const cimScript = "Get-CimInstance -ClassName Win32_VideoController -ErrorAction Stop | ForEach-Object { $_.Name }"
	const wmiScript = "Get-WmiObject -Class Win32_VideoController -ErrorAction Stop | ForEach-Object { $_.Name }"

	var probes []gpuProbe
	for _, shell := range []string{"powershell", "pwsh"} {
		for _, script := range []string{cimScript, wmiScript} {
			sh := shell
			sc := script
			probes = append(probes, gpuProbe{
				name: sh,
				run: func() []string {
					if _, err := exec.LookPath(sh); err != nil {
						return nil
					}
					out, err := runCommand(sh, "-NoProfile", "-NonInteractive", "-Command", sc)
					if err != nil {
						return nil
					}
					return splitNonEmptyLines(out)
				},
			})
		}
	}

	return append(probes,
		gpuProbe{name: "wmic", run: probeWMIC},
		gpuProbe{name: "registry", run: probeWindowsRegistry},
	)
}

func probeWMIC() []string {
	if _, err := exec.LookPath("wmic"); err != nil {
		return nil
	}
	out, err := runCommand("wmic", "path", "Win32_VideoController", "get", "Name", "/FORMAT:CSV")
	if err != nil {
		return nil
	}

	var names []string
	for _, line := range splitNonEmptyLines(out) {
		_, name, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "Name") {
			names = append(names, name)
		}
	}
	return names
}

func probeWindowsRegistry() []string {
	const displayClassKey = `HKLM\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`

	out, err := runCommand("reg", "query", displayClassKey, "/s", "/v", "DriverDesc")
	if err != nil {
		return nil
	}

	var names []string
	for _, line := range splitNonEmptyLines(out) {
		_, name, ok := strings.Cut(line, "REG_SZ")
		if !ok {
			continue
		}
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func probeSystemProfiler() []string {
	out, err := runCommand("system_profiler", "SPDisplaysDataType", "-json")
	if err != nil {
		log.Printf("gpu: system_profiler 查询失败: %v", err)
		return nil
	}

	var report struct {
		Displays []map[string]any `json:"SPDisplaysDataType"`
	}
	if json.Unmarshal([]byte(out), &report) != nil {
		return nil
	}

	var names []string
	for _, display := range report.Displays {
		for _, key := range []string{"sppci_model", "spdisplays_model", "_name"} {
			name, ok := display[key].(string)
			if !ok {
				continue
			}
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
				break
			}
		}
	}
	return names
}

func hasDRIRenderNode() bool {
	for _, pattern := range []string{"/dev/dri/renderD*", "/dev/dri/card*"} {
		if entries, err := filepath.Glob(pattern); err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

// DetectVendorsFromNames 从原始显卡名称列表归类并按优先级去重返回厂商列表。
func DetectVendorsFromNames(goos string, names []string) []GPUVendor {
	found := make(map[GPUVendor]bool, len(vendorPriority))
	for _, name := range names {
		if vendor, ok := MatchGPUVendor(name); ok {
			found[vendor] = true
		}
	}

	// macOS 上 VideoToolbox 由系统提供，即使型号串没能识别出厂商也一定可用。
	if goos == "darwin" && len(found) == 0 {
		found[GPUVendorApple] = true
	}

	vendors := make([]GPUVendor, 0, len(found))
	for _, vendor := range vendorPriority {
		if found[vendor] {
			vendors = append(vendors, vendor)
		}
	}
	return vendors
}

// ResolveHardwareDevices 根据平台、厂商优先级及 Linux DRI 可用性构造候选设备名与厂商映射。
func ResolveHardwareDevices(goos string, vendors []GPUVendor, driAvailable bool) ([]string, map[string][]string) {
	vendorDevices := make(map[string][]string, len(vendors))
	deviceNames := make([]string, 0, len(vendors))
	seen := make(map[string]bool)

	for _, vendor := range vendors {
		var usable []string
		for _, deviceName := range HardwareDeviceNames(goos, vendor) {
			if goos == "linux" && !driAvailable && (deviceName == "vaapi" || deviceName == "qsv") {
				continue
			}
			usable = append(usable, deviceName)
			if !seen[deviceName] {
				seen[deviceName] = true
				deviceNames = append(deviceNames, deviceName)
			}
		}
		if len(usable) > 0 {
			vendorDevices[string(vendor)] = usable
		}
	}
	return deviceNames, vendorDevices
}

func detectGPUVendors() []GPUVendor {
	var names []string

	switch runtime.GOOS {
	case "windows":
		names = append(names, probeNvidiaSMI()...)
		names = append(names, firstNonEmpty(windowsAdapterProbes())...)
	case "linux":
		names = append(names, probeNvidiaSMI()...)
		names = append(names, probeROCmSMI()...)
		names = append(names, firstNonEmpty([]gpuProbe{
			{name: "drm sysfs", run: probeDRMSysfs},
			{name: "lspci", run: probeLspci},
		})...)
	case "darwin":
		names = append(names, probeSystemProfiler()...)
	}

	vendors := DetectVendorsFromNames(runtime.GOOS, names)
	log.Printf("gpu: 显卡型号 %v，识别到厂商 %v", names, vendors)
	return vendors
}

// Snapshot 描述纯 Go 统一 GPU 探测结果的只读快照。
type Snapshot struct {
	Vendors       []GPUVendor
	DeviceNames   []string
	VendorDevices map[string][]string
}

var (
	cacheMu     sync.RWMutex
	cacheLoaded bool
	cachedSnap  Snapshot
	probeFunc   = defaultProbeSnapshot
)

func defaultProbeSnapshot() Snapshot {
	vendors := detectGPUVendors()
	driAvailable := runtime.GOOS != "linux" || hasDRIRenderNode()
	deviceNames, vendorDevices := ResolveHardwareDevices(runtime.GOOS, vendors, driAvailable)
	log.Printf("gpu: 候选硬件设备类型（按优先级）%v", deviceNames)
	return Snapshot{
		Vendors:       vendors,
		DeviceNames:   deviceNames,
		VendorDevices: vendorDevices,
	}
}

func getSnapshot() Snapshot {
	cacheMu.RLock()
	if cacheLoaded {
		snap := cachedSnap
		cacheMu.RUnlock()
		return snap
	}
	cacheMu.RUnlock()

	cacheMu.Lock()
	defer cacheMu.Unlock()
	if !cacheLoaded {
		cachedSnap = probeFunc()
		cacheLoaded = true
	}
	return cachedSnap
}

// SetProbeFuncForTest 允许单测注入无子进程的确定性 GPU 探测结果，返回清理函数。
func SetProbeFuncForTest(fn func() Snapshot) func() {
	cacheMu.Lock()
	prevFn := probeFunc
	prevLoaded := cacheLoaded
	prevSnap := cachedSnap
	if fn == nil {
		probeFunc = defaultProbeSnapshot
	} else {
		probeFunc = fn
	}
	cacheLoaded = false
	cachedSnap = Snapshot{}
	cacheMu.Unlock()

	return func() {
		cacheMu.Lock()
		probeFunc = prevFn
		cacheLoaded = prevLoaded
		cachedSnap = prevSnap
		cacheMu.Unlock()
	}
}

// GetSystemHardwareDevices 返回“厂商 -> 该厂商可用的硬件设备类型名”的副本。
func GetSystemHardwareDevices() map[string][]string {
	snap := getSnapshot()
	if len(snap.VendorDevices) == 0 {
		return nil
	}
	out := make(map[string][]string, len(snap.VendorDevices))
	for k, v := range snap.VendorDevices {
		out[k] = slices.Clone(v)
	}
	return out
}

// GetSystemHardwareVendors 按确定性优先级返回当前系统可用硬件厂商名列表。
func GetSystemHardwareVendors() []string {
	snap := getSnapshot()
	if len(snap.Vendors) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(snap.Vendors))
	for _, vendor := range snap.Vendors {
		if len(snap.VendorDevices[string(vendor)]) > 0 {
			out = append(out, string(vendor))
		}
	}
	return out
}

// GetCandidateHardwareDeviceNames 按优先级返回候选 FFmpeg 硬件设备类型名副本。
func GetCandidateHardwareDeviceNames() []string {
	snap := getSnapshot()
	if len(snap.DeviceNames) == 0 {
		return nil
	}
	return slices.Clone(snap.DeviceNames)
}
