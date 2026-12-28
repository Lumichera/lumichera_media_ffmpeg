package media

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"
)

// TestURLRepro is an opt-in local reproduction test. Set LUMICHERA_REPRO_VIDEO
// to a local video file to run it; otherwise the test is skipped.
func TestURLRepro(t *testing.T) {
	videoPath := os.Getenv("LUMICHERA_REPRO_VIDEO")
	if videoPath == "" {
		t.Skip("set LUMICHERA_REPRO_VIDEO to run local media reproduction")
	}
	data, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatalf("read %s: %v", videoPath, err)
	}
	src := &localFileSourceClient{files: map[string][]byte{"source": data}}
	srv := NewMediaServer("test", "test", &localFileCallbackProvider{client: src})
	st := &captureTranscodeStream{ctx: context.Background()}
	err = srv.TranscodeSegment(&mediav1.TranscodeSegmentRequest{
		Source:           &mediav1.SourceDescriptor{SourceHandle: "source", SizeBytes: int64(len(data))},
		StartTimeSeconds: 0,
		DurationSeconds:  9,
		TargetCodec:      "h264",
		OutputContainer:  "mpegts",
		Width:            "1080",
		Height:           "-1",
		Fps:              30,
		BitRate:          4000000,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "url_repro.ts")
	if err := os.WriteFile(outPath, st.data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s (%d bytes)", outPath, st.data.Len())
}
