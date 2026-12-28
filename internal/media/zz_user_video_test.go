package media

import (
 "context"
 "os"
 "testing"
 mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"
)

func TestUserVideoRepro(t *testing.T) {
 data, err := os.ReadFile(`C:\Users\Mazel\OneDrive\lumichera_service\src\file\Files\e453c66136b763d5896971db7e3d2658\merged.mp4`); if err != nil { t.Fatal(err) }
 src := &localFileSourceClient{files: map[string][]byte{"video": data}}
 s := NewMediaServer("test", "test", &localFileCallbackProvider{client: src})
 for _, tc := range []struct{name string; start, duration, fps int32}{{"full",0,0,0},{"segment",0,10,0},{"seek",5,5,0},{"fps30",0,10,30}} {
 t.Run(tc.name,func(t *testing.T){st:=&captureTranscodeStream{ctx:context.Background()}; err:=s.TranscodeSegment(&mediav1.TranscodeSegmentRequest{Source:&mediav1.SourceDescriptor{SourceHandle:"video",SizeBytes:int64(len(data))},StartTimeSeconds:tc.start,DurationSeconds:tc.duration,Fps:tc.fps,TargetCodec:"h264",OutputContainer:"mpegts"},st); if err!=nil {t.Fatal(err)}; if err:=os.WriteFile(`C:\Users\Mazel\.copilot\session-state\e18bea72-6498-4649-ad8e-9601212edb8b\files\user_`+tc.name+`.ts`,st.data.Bytes(),0600); err!=nil {t.Fatal(err)}; t.Logf("bytes=%d footer=%v",st.data.Len(),st.footer)})
 }
}
