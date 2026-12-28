package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	gpuv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/gpu/v1"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeHostGPUClient struct {
	gpuv1.HostGPUClient

	mu           sync.Mutex
	acquireCalls int
	resizeCalls  int
	releaseCalls int
	reportEvents []string
	acquireErr   error
	nextLeaseID  int
}

func (f *fakeHostGPUClient) Acquire(_ context.Context, req *gpuv1.AcquireRequest, _ ...grpc.CallOption) (*gpuv1.AcquireResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquireCalls++
	if f.acquireErr != nil {
		return nil, f.acquireErr
	}
	f.nextLeaseID++
	return &gpuv1.AcquireResponse{
		Lease: &gpuv1.LeaseInfo{
			LeaseId:        "lease-" + string(rune('0'+f.nextLeaseID)),
			DeviceId:       "cuda:0",
			VisibleIndex:   0,
			Quota:          req.GetQuota(),
			QuotaVersion:   1,
			TtlRemainingMs: 15000,
		},
	}, nil
}

func (f *fakeHostGPUClient) Renew(_ context.Context, _ *gpuv1.RenewRequest, _ ...grpc.CallOption) (*gpuv1.RenewResponse, error) {
	return &gpuv1.RenewResponse{TtlRemainingMs: 15000, QuotaVersion: 1}, nil
}

func (f *fakeHostGPUClient) Resize(_ context.Context, req *gpuv1.ResizeRequest, _ ...grpc.CallOption) (*gpuv1.ResizeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resizeCalls++
	return &gpuv1.ResizeResponse{
		Lease: &gpuv1.LeaseInfo{
			LeaseId:      req.GetLeaseId(),
			DeviceId:     "cuda:0",
			Quota:        req.GetTargetQuota(),
			QuotaVersion: req.GetExpectedQuotaVersion() + 1,
		},
	}, nil
}

func (f *fakeHostGPUClient) Release(_ context.Context, _ *gpuv1.ReleaseRequest, _ ...grpc.CallOption) (*gpuv1.ReleaseResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	return &gpuv1.ReleaseResponse{Released: true}, nil
}

func (f *fakeHostGPUClient) ReportUsage(_ context.Context, req *gpuv1.ReportUsageRequest, _ ...grpc.CallOption) (*gpuv1.ReportUsageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reportEvents = append(f.reportEvents, req.GetEventType())
	return &gpuv1.ReportUsageResponse{Accepted: true}, nil
}

func TestLimiterOffModeUsesLocalSemOnly(t *testing.T) {
	fakeGPU := &fakeHostGPUClient{}
	lim := NewConcurrencyLimiter("lumichera_media_ffmpeg", func() (gpuv1.HostGPUClient, func(), error) {
		return fakeGPU, func() {}, nil
	})
	if err := lim.Configure(SessionSettings{
		Mode:          ModeOff,
		HWConcurrency: 1,
		SWConcurrency: 1,
		GPUAuthorized: true,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	h1, err := lim.AcquireHardware(context.Background(), HardwareAcquireRequest{Workload: "video_transcode", NeedDecode: true, NeedEncode: true})
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := lim.AcquireHardware(ctx, HardwareAcquireRequest{Workload: "video_transcode"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected local hwSem to block second acquisition, got %v", err)
	}
	h1.Release()

	fakeGPU.mu.Lock()
	defer fakeGPU.mu.Unlock()
	if fakeGPU.acquireCalls != 0 || len(fakeGPU.reportEvents) != 0 {
		t.Fatalf("off mode must not call HostGPU: acquire=%d reports=%v", fakeGPU.acquireCalls, fakeGPU.reportEvents)
	}
}

func TestLimiterObserveModeReportsUsageAsync(t *testing.T) {
	fakeGPU := &fakeHostGPUClient{}
	lim := NewConcurrencyLimiter("lumichera_media_ffmpeg", func() (gpuv1.HostGPUClient, func(), error) {
		return fakeGPU, func() {}, nil
	})
	if err := lim.Configure(SessionSettings{
		Mode:          ModeObserve,
		HWConcurrency: 1,
		SWConcurrency: 1,
		GPUAuthorized: true,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	h, err := lim.AcquireHardware(context.Background(), HardwareAcquireRequest{Workload: "video_transcode", NeedDecode: true, NeedEncode: true})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	h.Release()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fakeGPU.mu.Lock()
		n := len(fakeGPU.reportEvents)
		fakeGPU.mu.Unlock()
		if n >= 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected start and end ReportUsage events, got %v", fakeGPU.reportEvents)
}

func TestLimiterEnforceDisablesLocalHWSemAndSupportsResizeAndFallback(t *testing.T) {
	fakeGPU := &fakeHostGPUClient{}
	lim := NewConcurrencyLimiter("lumichera_media_ffmpeg", func() (gpuv1.HostGPUClient, func(), error) {
		return fakeGPU, func() {}, nil
	})
	if err := lim.Configure(SessionSettings{
		Mode:          ModeEnforce,
		HWConcurrency: 1, // enforce 下本地 hwSem 必须禁用，不阻挡调度器并发签发
		SWConcurrency: 1,
		GPUAuthorized: true,
	}); err != nil {
		t.Fatalf("configure: %v", err)
	}

	h1, err := lim.AcquireHardware(context.Background(), HardwareAcquireRequest{Workload: "video_transcode", NeedDecode: true, NeedEncode: true, AllowFallback: true})
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	h2, err := lim.AcquireHardware(context.Background(), HardwareAcquireRequest{Workload: "video_transcode", NeedDecode: true, NeedEncode: true, AllowFallback: true})
	if err != nil {
		t.Fatalf("enforce mode must disable local hwSem so second lease is granted by HostGPU: %v", err)
	}

	if err := h1.Resize(context.Background(), true, false); err != nil {
		t.Fatalf("resize: %v", err)
	}
	h1.Release()
	h2.Release()

	fakeGPU.mu.Lock()
	if fakeGPU.acquireCalls != 2 || fakeGPU.resizeCalls != 1 || fakeGPU.releaseCalls != 2 {
		t.Fatalf("unexpected GPU calls: acquire=%d resize=%d release=%d", fakeGPU.acquireCalls, fakeGPU.resizeCalls, fakeGPU.releaseCalls)
	}
	fakeGPU.acquireErr = status.Error(codes.ResourceExhausted, "gpu busy")
	fakeGPU.mu.Unlock()

	_, err = lim.AcquireHardware(context.Background(), HardwareAcquireRequest{Workload: "video_transcode", AllowFallback: true})
	if !errors.Is(err, ErrGPUFallbackToSoftware) {
		t.Fatalf("expected ErrGPUFallbackToSoftware on ResourceExhausted, got %v", err)
	}

	// 软件路径在 enforce 模式下仍受 swSem 约束
	relSW, err := lim.AcquireSoftware(context.Background())
	if err != nil {
		t.Fatalf("acquire sw 1: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := lim.AcquireSoftware(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected swSem to block second software task in enforce mode, got %v", err)
	}
	relSW()
}

func TestResolveFFmpegDevice(t *testing.T) {
	dt, dev := ResolveFFmpegDevice(&gpuv1.LeaseInfo{DeviceId: "cuda:0", VisibleIndex: 2})
	if dt != astiav.HardwareDeviceTypeCUDA || dev != "2" {
		t.Fatalf("cuda mapping mismatch: %v %q", dt, dev)
	}
	dt, dev = ResolveFFmpegDevice(&gpuv1.LeaseInfo{DeviceId: "vaapi:/dev/dri/renderD129"})
	if dt != astiav.HardwareDeviceTypeVAAPI || dev != "/dev/dri/renderD129" {
		t.Fatalf("vaapi mapping mismatch: %v %q", dt, dev)
	}
	dt, dev = ResolveFFmpegDevice(&gpuv1.LeaseInfo{DeviceId: "videotoolbox:0"})
	if dt != astiav.HardwareDeviceTypeVideoToolbox || dev != "" {
		t.Fatalf("videotoolbox mapping mismatch: %v %q", dt, dev)
	}
}

func TestRotateImageIfNeeded(t *testing.T) {
	// 2x1 图像：(0,0)=红, (1,0)=绿
	src := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	red := color.NRGBA{R: 255, A: 255}
	green := color.NRGBA{G: 255, A: 255}
	src.SetNRGBA(0, 0, red)
	src.SetNRGBA(1, 0, green)

	rot90 := rotateImageIfNeeded(src, 90)
	if rot90.Bounds().Dx() != 1 || rot90.Bounds().Dy() != 2 {
		t.Fatalf("90 deg bounds = %v, want 1x2", rot90.Bounds())
	}
	if rot90.At(0, 0) != red || rot90.At(0, 1) != green {
		t.Fatalf("unexpected 90 deg pixels: (0,0)=%v (0,1)=%v", rot90.At(0, 0), rot90.At(0, 1))
	}

	rot180 := rotateImageIfNeeded(src, 180)
	if rot180.Bounds().Dx() != 2 || rot180.Bounds().Dy() != 1 {
		t.Fatalf("180 deg bounds = %v, want 2x1", rot180.Bounds())
	}
	if rot180.At(0, 0) != green || rot180.At(1, 0) != red {
		t.Fatalf("unexpected 180 deg pixels")
	}
}

type fakeSourceClient struct {
	mediav1.MediaSourceClient
	data  []byte
	reads atomic.Int32
}

func (f *fakeSourceClient) ReadAt(_ context.Context, req *mediav1.ReadAtRequest, _ ...grpc.CallOption) (*mediav1.ReadAtResponse, error) {
	f.reads.Add(1)
	off := int(req.GetOffset())
	if off >= len(f.data) {
		return &mediav1.ReadAtResponse{Eof: true, TotalSize: int64(len(f.data))}, nil
	}
	end := off + int(req.GetLength())
	if end > len(f.data) {
		end = len(f.data)
	}
	return &mediav1.ReadAtResponse{
		Data:      append([]byte(nil), f.data[off:end]...),
		Eof:       end >= len(f.data),
		TotalSize: int64(len(f.data)),
	}, nil
}

func TestRemoteSourceReaderAndSegmentWriter(t *testing.T) {
	payload := bytes.Repeat([]byte("lumichera-media-"), 200)
	fc := &fakeSourceClient{data: payload}
	r, err := NewRemoteSourceReader(context.Background(), fc, &mediav1.SourceDescriptor{
		SourceHandle:      "h1",
		SizeBytes:         int64(len(payload)),
		MaxReadChunkBytes: 512,
	})
	if err != nil {
		t.Fatalf("new reader: %v", err)
	}
	defer r.Close()

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read all: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes want %d", len(got), len(payload))
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	buf := make([]byte, 16)
	if _, err := io.ReadFull(r, buf); err != nil || string(buf) != "lumichera-media-" {
		t.Fatalf("read after seek failed: %q err=%v", string(buf), err)
	}

	headers := 0
	var out bytes.Buffer
	w := NewSegmentStreamWriter("mpegts", func() error {
		headers++
		return nil
	}, func(b []byte) error {
		out.Write(b)
		return nil
	})
	if !w.CanRollback() {
		t.Fatal("writer must allow rollback before first write")
	}
	if _, err := w.Write([]byte("ts-bytes")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if w.CanRollback() || headers != 1 || out.String() != "ts-bytes" || w.BytesWritten() != 8 {
		t.Fatalf("unexpected writer state: rollback=%v headers=%d out=%q written=%d", w.CanRollback(), headers, out.String(), w.BytesWritten())
	}
}
