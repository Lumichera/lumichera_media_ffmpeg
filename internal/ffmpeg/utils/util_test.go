package utils

import "testing"

func TestNormalizeRotationDegreesAndFilter(t *testing.T) {
	cases := []struct {
		angle  float64
		deg    int
		filter string
	}{
		{0, 0, ""},
		{0.4, 0, ""},
		{-0.5, 0, ""},
		{90, 90, "transpose=clock"},
		{89.6, 90, "transpose=clock"},
		{90.8, 90, "transpose=clock"},
		{-270, 90, "transpose=clock"},
		{180, 180, "transpose=clock,transpose=clock"},
		{-180, 180, "transpose=clock,transpose=clock"},
		{179.5, 180, "transpose=clock,transpose=clock"},
		{270, 270, "transpose=cclock"},
		{-90, 270, "transpose=cclock"},
		{-90.4, 270, "transpose=cclock"},
		{45, 0, ""},
	}
	for _, tc := range cases {
		if got := NormalizeRotationDegrees(tc.angle); got != tc.deg {
			t.Errorf("NormalizeRotationDegrees(%v) = %d, want %d", tc.angle, got, tc.deg)
		}
		if got := GetRotationFilterContent(tc.angle); got != tc.filter {
			t.Errorf("GetRotationFilterContent(%v) = %q, want %q", tc.angle, got, tc.filter)
		}
	}
}

func TestParseStringPathRepeatable(t *testing.T) {
	for i := 0; i < 3; i++ {
		in, out, err := ParseStringPath("a.mp4", "b.ts")
		if err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
		if *in != "a.mp4" || *out != "b.ts" {
			t.Fatalf("unexpected paths: %q %q", *in, *out)
		}
	}
}
