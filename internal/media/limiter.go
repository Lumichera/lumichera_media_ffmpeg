package media

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
	gpuv1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/gpu/v1"
	mediav1 "lumichera_media_ffmpeg/internal/sdk/proto/plugin/media/v1"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ModeOff     = "off"
	ModeObserve = "observe"
	ModeEnforce = "enforce"

	defaultVideoLeaseTTL   = 15 * time.Second
	defaultTranscodeVRAM   = 512 * 1024 * 1024 // 512 MiB conservative default per HW transcode
	defaultPreviewVRAM     = 256 * 1024 * 1024 // 256 MiB conservative default per HW preview
	singleSideTranscodeMem = 320 * 1024 * 1024
)

// ErrGPUFallbackToSoftware 表示调度器拒绝或不可用且允许软件回退。
var ErrGPUFallbackToSoftware = errors.New("gpu scheduler declined hardware lease; fallback to software")

// GPUClientProvider 按需借出反向 mTLS HostGPUClient（避免长期缓存失效连接）。
type GPUClientProvider func() (client gpuv1.HostGPUClient, release func(), err error)

// SessionSettings 保存宿主通过 ConfigureSession 下发的生效模式与归一化并发上限。
type SessionSettings struct {
	Mode          string
	HWConcurrency int
	SWConcurrency int
	GPUAuthorized bool
}

// ConcurrencyLimiter 实现三模式单一有效硬件限流器：
//   - off：仅本地 hwSem + swSem
//   - observe：本地 hwSem + swSem，并异步调用 HostGPU.ReportUsage
//   - enforce：关闭本地 hwSem，硬件并发与显存完全由 HostGPU 租约控制；软件路径继续由本地 swSem 控制
type ConcurrencyLimiter struct {
	pluginID    string
	gpuProvider GPUClientProvider

	mu       sync.RWMutex
	settings SessionSettings
	hwSem    chan struct{}
	swSem    chan struct{}
}

func NewConcurrencyLimiter(pluginID string, gpuProvider GPUClientProvider) *ConcurrencyLimiter {
	defaultSW := runtime.NumCPU() / 2
	if defaultSW < 1 {
		defaultSW = 1
	}
	l := &ConcurrencyLimiter{
		pluginID:    pluginID,
		gpuProvider: gpuProvider,
	}
	l.Configure(SessionSettings{
		Mode:          ModeOff,
		HWConcurrency: 1,
		SWConcurrency: defaultSW,
		GPUAuthorized: false,
	})
	return l
}

// Configure 原子应用宿主下发的会话调度配置。
func (l *ConcurrencyLimiter) Configure(s SessionSettings) error {
	mode := strings.ToLower(strings.TrimSpace(s.Mode))
	switch mode {
	case "", ModeOff:
		mode = ModeOff
	case ModeObserve, ModeEnforce:
	default:
		return fmt.Errorf("unsupported gpu_scheduler_mode %q", s.Mode)
	}
	hw := s.HWConcurrency
	if hw < 1 {
		hw = 1
	}
	sw := s.SWConcurrency
	if sw < 1 {
		sw = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settings = SessionSettings{
		Mode:          mode,
		HWConcurrency: hw,
		SWConcurrency: sw,
		GPUAuthorized: s.GPUAuthorized,
	}
	if mode == ModeEnforce {
		// enforce 模式下禁止本地 hwSem 叠加限流，避免双重队列/隐式上限。
		l.hwSem = nil
	} else {
		l.hwSem = make(chan struct{}, hw)
	}
	l.swSem = make(chan struct{}, sw)
	return nil
}

func (l *ConcurrencyLimiter) Settings() SessionSettings {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.settings
}

// HardwareAcquireRequest 描述一次硬件解码/转码请求的资源需求。
type HardwareAcquireRequest struct {
	Workload     string // "video_transcode" | "video_preview"
	NeedDecode   bool
	NeedEncode   bool
	VRAMBytes    int64
	Hints        *mediav1.GPUDispatchHints
	AllowFallback bool
}

// HardwareLeaseHandle 代表本次任务持有的硬件准入（本地 hwSem 槽位或 enforce 模式 HostGPU 租约）。
type HardwareLeaseHandle struct {
	limiter      *ConcurrencyLimiter
	mode         string
	localRelease func()

	// enforce 模式租约状态
	lease        *gpuv1.LeaseInfo
	mu           sync.Mutex
	quotaVersion uint64
	cancelRenew  context.CancelFunc
	renewDone    chan struct{}
	released     atomic.Bool

	// observe 模式观测标识
	observeStageID string
	observeSeq     atomic.Uint64
	observeDevice  string
	observeWork    string
	observeQuota   *gpuv1.ResourceQuota
}

// Lease 返回 enforce 模式下宿主签发的 GPU 租约（off/observe 模式为 nil）。
func (h *HardwareLeaseHandle) Lease() *gpuv1.LeaseInfo {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lease
}

// DeviceBinding 根据租约信息解析应传给 FFmpeg 的硬件设备类型与设备参数。
// 若非 enforce 模式（无租约），返回 HardwareDeviceTypeNone 表示由插件按探测列表依次尝试。
func (h *HardwareLeaseHandle) DeviceBinding() (astiav.HardwareDeviceType, string) {
	if h == nil {
		return astiav.HardwareDeviceTypeNone, ""
	}
	lease := h.Lease()
	if lease == nil {
		return astiav.HardwareDeviceTypeNone, ""
	}
	return ResolveFFmpegDevice(lease)
}

// Resize 在单侧硬件命中时（如仅硬解或仅硬编）主动缩减未命中的槽位与显存配额。
func (h *HardwareLeaseHandle) Resize(ctx context.Context, usedHWDecode, usedHWEncode bool) error {
	if h == nil || h.mode != ModeEnforce || h.released.Load() {
		return nil
	}
	if usedHWDecode == usedHWEncode {
		return nil
	}
	h.mu.Lock()
	lease := h.lease
	qver := h.quotaVersion
	h.mu.Unlock()
	if lease == nil {
		return nil
	}
	if h.limiter.gpuProvider == nil {
		return nil
	}
	client, releaseConn, err := h.limiter.gpuProvider()
	if err != nil {
		return err
	}
	defer releaseConn()

	decodeSlots := int32(0)
	if usedHWDecode {
		decodeSlots = 1
	}
	encodeSlots := int32(0)
	if usedHWEncode {
		encodeSlots = 1
	}
	targetVRAM := singleSideTranscodeMem
	if lease.GetQuota() != nil && lease.GetQuota().GetVramBytes() > 0 && lease.GetQuota().GetVramBytes() < int64(targetVRAM) {
		targetVRAM = int(lease.GetQuota().GetVramBytes())
	}

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := client.Resize(reqCtx, &gpuv1.ResizeRequest{
		OpId:                 uuid.NewString(),
		LeaseId:              lease.GetLeaseId(),
		ExpectedQuotaVersion: qver,
		TargetQuota: &gpuv1.ResourceQuota{
			VramBytes:   int64(targetVRAM),
			VideoSlots:  1,
			DecodeSlots: decodeSlots,
			EncodeSlots: encodeSlots,
		},
	})
	if err != nil {
		return err
	}
	if resp.GetLease() != nil {
		h.mu.Lock()
		h.lease = resp.GetLease()
		h.quotaVersion = resp.GetLease().GetQuotaVersion()
		h.mu.Unlock()
	}
	return nil
}

// Release 幂等归还硬件槽位或 GPU 租约。调用前调用方必须已先销毁 FFmpeg 硬件上下文。
func (h *HardwareLeaseHandle) Release() {
	if h == nil || !h.released.CompareAndSwap(false, true) {
		return
	}
	if h.cancelRenew != nil {
		h.cancelRenew()
	}
	if h.renewDone != nil {
		<-h.renewDone
	}
	if h.mode == ModeEnforce {
		h.mu.Lock()
		lease := h.lease
		qver := h.quotaVersion
		h.mu.Unlock()
		if lease != nil && h.limiter.gpuProvider != nil {
			if client, releaseConn, err := h.limiter.gpuProvider(); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, relErr := client.Release(ctx, &gpuv1.ReleaseRequest{
					OpId:                 uuid.NewString(),
					LeaseId:              lease.GetLeaseId(),
					ExpectedQuotaVersion: qver,
				})
				cancel()
				releaseConn()
				if relErr != nil {
					log.Printf("media: release GPU lease %s failed: %v", lease.GetLeaseId(), relErr)
				}
			}
		}
	}
	if h.mode == ModeObserve && h.observeStageID != "" {
		h.limiter.reportObserveAsync(h.observeStageID, h.observeSeq.Add(1), "end", h.observeDevice, h.observeWork, h.observeQuota)
	}
	if h.localRelease != nil {
		h.localRelease()
	}
}

// AcquireHardware 按当前模式获取硬件准入。
func (l *ConcurrencyLimiter) AcquireHardware(ctx context.Context, req HardwareAcquireRequest) (*HardwareLeaseHandle, error) {
	l.mu.RLock()
	settings := l.settings
	hwSem := l.hwSem
	l.mu.RUnlock()

	quota := buildVideoQuota(req)

	if settings.Mode == ModeEnforce {
		if !settings.GPUAuthorized || l.gpuProvider == nil {
			if req.AllowFallback {
				return nil, ErrGPUFallbackToSoftware
			}
			return nil, errors.New("gpu scheduler enforce mode active but plugin is not authorized for GPU")
		}
		return l.acquireEnforceLease(ctx, req, quota)
	}

	// off / observe 模式：由本地 hwSem 管控硬件并发。
	if hwSem != nil {
		select {
		case hwSem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	handle := &HardwareLeaseHandle{
		limiter: l,
		mode:    settings.Mode,
		localRelease: func() {
			if hwSem != nil {
				<-hwSem
			}
		},
	}
	if settings.Mode == ModeObserve {
		handle.observeStageID = uuid.NewString()
		handle.observeWork = req.Workload
		handle.observeQuota = quota
		handle.observeDevice = "auto"
		l.reportObserveAsync(handle.observeStageID, handle.observeSeq.Add(1), "start", handle.observeDevice, req.Workload, quota)
	}
	return handle, nil
}

func (l *ConcurrencyLimiter) acquireEnforceLease(ctx context.Context, req HardwareAcquireRequest, quota *gpuv1.ResourceQuota) (*HardwareLeaseHandle, error) {
	client, releaseConn, err := l.gpuProvider()
	if err != nil {
		if req.AllowFallback {
			return nil, fmt.Errorf("%w: callback dial: %v", ErrGPUFallbackToSoftware, err)
		}
		return nil, err
	}
	defer releaseConn()

	var taskID, taskToken string
	var priority int32 = 50
	var acquireDeadlineMs, taskDeadlineMs int64
	if req.Hints != nil {
		taskID = req.Hints.GetTaskId()
		taskToken = req.Hints.GetTaskToken()
		if req.Hints.GetPriority() != 0 {
			priority = req.Hints.GetPriority()
		}
		acquireDeadlineMs = req.Hints.GetAcquireDeadlineUnixMs()
		taskDeadlineMs = req.Hints.GetTaskDeadlineUnixMs()
	}
	if taskID == "" {
		taskID = uuid.NewString()
	}

	reqID := uuid.NewString()
	acqReq := &gpuv1.AcquireRequest{
		RequestId:             reqID,
		TaskId:                taskID,
		TaskToken:             taskToken,
		OwnerType:             "media_plugin",
		OwnerId:               l.pluginID,
		Workload:              req.Workload,
		Priority:              priority,
		Quota:                 quota,
		AllowSoftwareFallback: req.AllowFallback,
		AcquireDeadlineUnixMs: acquireDeadlineMs,
		TaskDeadlineUnixMs:    taskDeadlineMs,
		LeaseTtlMs:            defaultVideoLeaseTTL.Milliseconds(),
	}

	resp, err := client.Acquire(ctx, acqReq)
	if err != nil {
		// 若客户端 ctx 已取消，异步补偿 Cancel 防止孤儿租约泄漏。
		if ctx.Err() != nil {
			go l.compensateCancel(reqID)
			return nil, ctx.Err()
		}
		st, _ := status.FromError(err)
		if req.AllowFallback && isFallbackableGPUCode(st.Code()) {
			return nil, fmt.Errorf("%w: %v", ErrGPUFallbackToSoftware, st.Message())
		}
		return nil, err
	}
	lease := resp.GetLease()
	if lease == nil || lease.GetLeaseId() == "" {
		if req.AllowFallback {
			return nil, ErrGPUFallbackToSoftware
		}
		return nil, errors.New("gpu scheduler returned empty lease")
	}

	renewCtx, cancelRenew := context.WithCancel(context.Background())
	handle := &HardwareLeaseHandle{
		limiter:      l,
		mode:         ModeEnforce,
		lease:        lease,
		quotaVersion: lease.GetQuotaVersion(),
		cancelRenew:  cancelRenew,
		renewDone:    make(chan struct{}),
	}
	go handle.runRenewLoop(renewCtx)
	return handle, nil
}

func (l *ConcurrencyLimiter) compensateCancel(requestID string) {
	if l.gpuProvider == nil {
		return
	}
	client, releaseConn, err := l.gpuProvider()
	if err != nil {
		return
	}
	defer releaseConn()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.Cancel(ctx, &gpuv1.CancelRequest{RequestId: requestID})
	if err != nil {
		return
	}
	if resp.GetAlreadyGranted() && resp.GetLease() != nil {
		_, _ = client.Release(ctx, &gpuv1.ReleaseRequest{
			OpId:                 uuid.NewString(),
			LeaseId:              resp.GetLease().GetLeaseId(),
			ExpectedQuotaVersion: resp.GetLease().GetQuotaVersion(),
		})
	}
}

func (h *HardwareLeaseHandle) runRenewLoop(ctx context.Context) {
	defer close(h.renewDone)

	ttl := defaultVideoLeaseTTL
	h.mu.Lock()
	if h.lease != nil && h.lease.GetTtlRemainingMs() > 0 {
		ttl = time.Duration(h.lease.GetTtlRemainingMs()) * time.Millisecond
	}
	h.mu.Unlock()
	interval := ttl / 3
	if interval < 1*time.Second {
		interval = 1 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if h.released.Load() || h.limiter.gpuProvider == nil {
				return
			}
			h.mu.Lock()
			leaseID := h.lease.GetLeaseId()
			h.mu.Unlock()

			client, releaseConn, err := h.limiter.gpuProvider()
			if err != nil {
				continue
			}
			rCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err = client.Renew(rCtx, &gpuv1.RenewRequest{
				OpId:       uuid.NewString(),
				LeaseId:    leaseID,
				LeaseTtlMs: defaultVideoLeaseTTL.Milliseconds(),
			})
			cancel()
			releaseConn()
			if err != nil {
				log.Printf("media: renew GPU lease %s failed: %v", leaseID, err)
			}
		}
	}
}

// AcquireSoftware 在所有模式下（off / observe / enforce）通过本地 swSem 管控软件编解码并发。
func (l *ConcurrencyLimiter) AcquireSoftware(ctx context.Context) (func(), error) {
	l.mu.RLock()
	swSem := l.swSem
	l.mu.RUnlock()
	if swSem == nil {
		return func() {}, nil
	}
	select {
	case swSem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-swSem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *ConcurrencyLimiter) reportObserveAsync(stageID string, seq uint64, eventType, deviceID, workload string, quota *gpuv1.ResourceQuota) {
	if l.gpuProvider == nil {
		return
	}
	go func() {
		client, releaseConn, err := l.gpuProvider()
		if err != nil {
			return
		}
		defer releaseConn()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = client.ReportUsage(ctx, &gpuv1.ReportUsageRequest{
			StageId:         stageID,
			Seq:             seq,
			EventType:       eventType,
			DeviceId:        deviceID,
			Workload:        workload,
			Quota:           quota,
			TimestampUnixMs: time.Now().UnixMilli(),
		})
	}()
}

func buildVideoQuota(req HardwareAcquireRequest) *gpuv1.ResourceQuota {
	vram := req.VRAMBytes
	if vram <= 0 {
		if req.Workload == "video_preview" {
			vram = defaultPreviewVRAM
		} else {
			vram = defaultTranscodeVRAM
		}
	}
	var dec, enc int32
	if req.NeedDecode {
		dec = 1
	}
	if req.NeedEncode {
		enc = 1
	}
	return &gpuv1.ResourceQuota{
		VramBytes:   vram,
		VideoSlots:  1,
		DecodeSlots: dec,
		EncodeSlots: enc,
	}
}

func isFallbackableGPUCode(c codes.Code) bool {
	switch c {
	case codes.ResourceExhausted, codes.DeadlineExceeded, codes.FailedPrecondition, codes.Unavailable, codes.PermissionDenied:
		return true
	default:
		return false
	}
}

// ResolveFFmpegDevice 将宿主 GPU 调度器租约映射为 FFmpeg av_hwdevice_ctx_create 所需的设备类型与设备参数。
func ResolveFFmpegDevice(lease *gpuv1.LeaseInfo) (astiav.HardwareDeviceType, string) {
	if lease == nil {
		return astiav.HardwareDeviceTypeNone, ""
	}
	devID := strings.TrimSpace(lease.GetDeviceId())
	lower := strings.ToLower(devID)

	var devType astiav.HardwareDeviceType
	switch {
	case strings.HasPrefix(lower, "cuda"):
		devType = astiav.HardwareDeviceTypeCUDA
	case strings.HasPrefix(lower, "qsv"):
		devType = astiav.HardwareDeviceTypeQSV
	case strings.HasPrefix(lower, "vaapi"):
		devType = astiav.HardwareDeviceTypeVAAPI
	case strings.HasPrefix(lower, "d3d11"):
		devType = astiav.HardwareDeviceTypeD3D11VA
	case strings.HasPrefix(lower, "dxva2"):
		devType = astiav.HardwareDeviceTypeDXVA2
	case strings.HasPrefix(lower, "videotoolbox"):
		devType = astiav.HardwareDeviceTypeVideoToolbox
	default:
		// 回退到按后缀或类型名查找
		if idx := strings.IndexByte(lower, ':'); idx > 0 {
			devType = astiav.FindHardwareDeviceTypeByName(lower[:idx])
		} else {
			devType = astiav.FindHardwareDeviceTypeByName(lower)
		}
	}
	if devType == astiav.HardwareDeviceTypeNone {
		return astiav.HardwareDeviceTypeNone, ""
	}

	switch devType {
	case astiav.HardwareDeviceTypeCUDA:
		if lease.GetVisibleIndex() >= 0 {
			return devType, strconv.Itoa(int(lease.GetVisibleIndex()))
		}
		return devType, ""
	case astiav.HardwareDeviceTypeVAAPI:
		if strings.Contains(devID, "/dev/dri/") {
			idx := strings.Index(devID, "/dev/dri/")
			return devType, devID[idx:]
		}
		return devType, ""
	case astiav.HardwareDeviceTypeD3D11VA, astiav.HardwareDeviceTypeDXVA2:
		if lease.GetVisibleIndex() > 0 {
			return devType, strconv.Itoa(int(lease.GetVisibleIndex()))
		}
		return devType, ""
	case astiav.HardwareDeviceTypeVideoToolbox, astiav.HardwareDeviceTypeQSV:
		return devType, ""
	default:
		return devType, ""
	}
}
