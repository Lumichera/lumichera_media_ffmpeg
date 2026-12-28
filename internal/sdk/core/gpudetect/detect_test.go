package gpudetect

import (
	"slices"
	"testing"
)

func TestMatchGPUVendorAndPriority(t *testing.T) {
	vendors := DetectVendorsFromNames("windows", []string{
		"Microsoft Basic Display Adapter",
		"Intel(R) UHD Graphics 770",
		"NVIDIA GeForce RTX 4070",
		"AMD Radeon RX 7800 XT",
	})
	want := []GPUVendor{GPUVendorNVIDIA, GPUVendorAMD, GPUVendorIntel}
	if !slices.Equal(vendors, want) {
		t.Fatalf("vendors = %v, want %v", vendors, want)
	}
}

func TestResolveHardwareDevicesLinuxDRIFilter(t *testing.T) {
	vendors := []GPUVendor{GPUVendorNVIDIA, GPUVendorAMD, GPUVendorIntel}

	namesNoDRI, mapNoDRI := ResolveHardwareDevices("linux", vendors, false)
	if !slices.Equal(namesNoDRI, []string{"cuda"}) {
		t.Fatalf("namesNoDRI = %v, want [cuda]", namesNoDRI)
	}
	if _, ok := mapNoDRI["amd"]; ok {
		t.Fatalf("amd vaapi should be filtered out when /dev/dri is unavailable")
	}
	if _, ok := mapNoDRI["intel"]; ok {
		t.Fatalf("intel qsv/vaapi should be filtered out when /dev/dri is unavailable")
	}

	namesWithDRI, mapWithDRI := ResolveHardwareDevices("linux", vendors, true)
	want := []string{"cuda", "vaapi", "qsv"}
	if !slices.Equal(namesWithDRI, want) {
		t.Fatalf("namesWithDRI = %v, want %v", namesWithDRI, want)
	}
	if !slices.Equal(mapWithDRI["intel"], []string{"qsv", "vaapi"}) {
		t.Fatalf("intel devices = %v, want [qsv vaapi]", mapWithDRI["intel"])
	}
}

func TestGetSystemHardwareVendorsDeterministicAndIsolated(t *testing.T) {
	restore := SetProbeFuncForTest(func() Snapshot {
		vendors := []GPUVendor{GPUVendorNVIDIA, GPUVendorIntel}
		names, vm := ResolveHardwareDevices("windows", vendors, true)
		return Snapshot{
			Vendors:       vendors,
			DeviceNames:   names,
			VendorDevices: vm,
		}
	})
	defer restore()

	vendors := GetSystemHardwareVendors()
	if !slices.Equal(vendors, []string{"nvidia", "intel"}) {
		t.Fatalf("vendors = %v, want [nvidia intel]", vendors)
	}

	devices := GetSystemHardwareDevices()
	devices["nvidia"][0] = "mutated"
	if got := GetSystemHardwareDevices()["nvidia"][0]; got != "cuda" {
		t.Fatalf("cache mutated externally: got %q, want cuda", got)
	}
}
