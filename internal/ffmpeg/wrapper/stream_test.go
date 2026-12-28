package wrapper

import "testing"

func TestFormatH264CodecString(t *testing.T) {
	// 标准 avcC: version=1, profile=0x64 (High), constraints=0x00, level=0x28 (4.0)
	avcC := []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	if got := formatH264CodecString(100, 40, avcC); got != "avc1.640028" {
		t.Fatalf("avcC got %q, want avc1.640028", got)
	}

	// 无 avcC，FFmpeg Constrained Baseline profile = 578 (66 | 512), level = 31 (0x1F)
	if got := formatH264CodecString(578, 31, nil); got != "avc1.42E01F" {
		t.Fatalf("constrained baseline got %q, want avc1.42E01F", got)
	}
}

func TestFormatHEVCCodecString(t *testing.T) {
	// 构造 23 字节 hvcC：
	// byte 1: profile_space=0, tier=0(L), profile_idc=1 (Main) => 0x01
	// bytes 2..5: compatibility_flags = 0x60000000 => reverse32 = 0x00000006 => "6"
	// bytes 6..11: constraint_indicator_flags = B0 00 00 00 00 00
	// byte 12: level_idc = 93 (3.1)
	hvcC := make([]byte, 23)
	hvcC[0] = 1
	hvcC[1] = 0x01
	hvcC[2] = 0x60
	hvcC[6] = 0xB0
	hvcC[12] = 93

	if got := formatHEVCCodecString(hvcC); got != "hev1.1.6.L93.B0" {
		t.Fatalf("hevc Main L3.1 got %q, want hev1.1.6.L93.B0", got)
	}

	// Main 10 High tier: profile_space=0, tier=1(H), profile_idc=2 => 0x22
	// compatibility_flags = 0x20000000 => reverse32 = 0x00000004 => "4"
	// level_idc = 150 (5.0), constraint = 90 00 00 00 00 00
	hvcC[1] = 0x22
	hvcC[2] = 0x20
	hvcC[6] = 0x90
	hvcC[12] = 150
	if got := formatHEVCCodecString(hvcC); got != "hev1.2.4.H150.90" {
		t.Fatalf("hevc Main10 H5.0 got %q, want hev1.2.4.H150.90", got)
	}
}

func TestFormatAV1CodecString(t *testing.T) {
	// ISO BMFF av1C:
	// byte 0: 0x81 (marker=1, version=1)
	// byte 1: seq_profile=0 (bits 7..5), seq_level_idx_0=8 (bits 4..0) => 0x08
	// byte 2: seq_tier_0=0 (M), high_bitdepth=0 (8-bit), twelve_bit=0 => 0x00
	av1C := []byte{0x81, 0x08, 0x00, 0x00}
	if got := formatAV1CodecString(av1C); got != "av01.0.08M.08" {
		t.Fatalf("av1 Main 8bit got %q, want av01.0.08M.08", got)
	}

	// seq_profile=0, seq_level_idx_0=13 (0x0D), seq_tier_0=1 (H), high_bitdepth=1, twelve_bit=0 => 10-bit
	// byte 2: 1100_0000 = 0xC0
	av1C = []byte{0x81, 0x0D, 0xC0, 0x00}
	if got := formatAV1CodecString(av1C); got != "av01.0.13H.10" {
		t.Fatalf("av1 10bit High got %q, want av01.0.13H.10", got)
	}

	// seq_profile=2 (010_00000 = 0x40), level=4 => 0x44; tier=0(M), high_bitdepth=1, twelve_bit=1 => 0x60 (12-bit)
	av1C = []byte{0x81, 0x44, 0x60, 0x00}
	if got := formatAV1CodecString(av1C); got != "av01.2.04M.12" {
		t.Fatalf("av1 12bit got %q, want av01.2.04M.12", got)
	}
}
