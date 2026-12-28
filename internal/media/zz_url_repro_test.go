package media
import (
 "context"
 "os"
 "testing"
 mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"
)
func TestURLRepro(t *testing.T) {
 data,err:=os.ReadFile(`C:\Users\Mazel\OneDrive\lumichera_service\src\file\Files\e453c66136b763d5896971db7e3d2658\merged.mp4`); if err!=nil {t.Fatal(err)}
 src:=&localFileSourceClient{files:map[string][]byte{"source":data}}
 srv:=NewMediaServer("test","test",&localFileCallbackProvider{client:src})
 st:=&captureTranscodeStream{ctx:context.Background()}
 err=srv.TranscodeSegment(&mediav1.TranscodeSegmentRequest{Source:&mediav1.SourceDescriptor{SourceHandle:"source",SizeBytes:int64(len(data))},StartTimeSeconds:0,DurationSeconds:9,TargetCodec:"h264",OutputContainer:"mpegts",Width:"1080",Height:"-1",Fps:30,BitRate:4000000},st); if err!=nil {t.Fatal(err)}
 if err=os.WriteFile(`C:\Users\Mazel\.copilot\session-state\e18bea72-6498-4649-ad8e-9601212edb8b\files\url_repro.ts`,st.data.Bytes(),0600);err!=nil {t.Fatal(err)}
}
