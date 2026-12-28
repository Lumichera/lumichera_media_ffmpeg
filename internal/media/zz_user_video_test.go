package media

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"
)

// TestUserVideoRepro is an opt-in local reproduction test. Set
// LUMICHERA_REPRO_VIDEO to a local video file to run it; otherwise the test is
// skipped.
func TestUserVideoRepro(t *testing.T) {
	videoPath := os.Getenv("LUMICHERA_REPRO_VIDEO")
	if videoPath == "" {
		t.Skip("set LUMICHERA_REPRO_VIDEO to run local media reproduction")
	}
	data, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatalf("read %s: %v", videoPath, err)
	}
	src := &localFileSourceClient{files: map[string][]byte{"video": data}}
	srv := NewMediaServer("test", "test", &localFileCallbackProvider{client: src})
	cases := []struct {
		name            string
		start, duration int32
		fps             int32
	}{
		{"full", 0, 0, 0},
		{"segment", 0, 10, 0},
		{"seek", 5, 5, 0},
		{"fps30", 0, 10, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &captureTranscodeStream{ctx: context.Background()}
			err := srv.TranscodeSegment(&mediav1.TranscodeSegmentRequest{
				Source:           &mediav1.SourceDescriptor{SourceHandle: "video", SizeBytes: int64(len(data))},
				StartTimeSeconds: tc.start,
				DurationSeconds:  tc.duration,
				Fps:              tc.fps,
				TargetCodec:      "h264",
				OutputContainer:  "mpegts",
			}, st)
			if err != nil {
				t.Fatal(err)
			}
			outPath := filepath.Join(t.TempDir(), "user_"+tc.name+".ts")
			if err := os.WriteFile(outPath, st.data.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Logf("bytes=%d footer=%v", st.data.Len(), st.footer)
		})
	}
}
