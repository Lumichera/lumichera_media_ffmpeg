package utils

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
)

// ErrHardwareOutOfMemory 表示 GPU/硬件编解码因显存不足失败，调用方应回退软件路径。
var ErrHardwareOutOfMemory = errors.New("gpu out of memory")

// unattributedOOMWindow 是无法归因到具体 AVCodecContext/AVHWDeviceContext 指针时的短时提示窗口。
// 仅在硬件任务自身已返回错误时才会辅助判断，不会污染并发中的其他正常任务或软件任务。
const unattributedOOMWindow = 500 * time.Millisecond

type oomRegistry struct {
	mu                  sync.RWMutex
	scopes              map[uintptr]*OOMScope
	lastUnattributedNs  atomic.Int64
}

var globalOOMRegistry = &oomRegistry{
	scopes: make(map[uintptr]*OOMScope),
}

// OOMScope 表示单个硬件任务的 OOM 归因作用域，按上下文 C 指针隔离并发转码任务。
type OOMScope struct {
	mu          sync.Mutex
	ptrs        []uintptr
	oomDetected atomic.Bool
	closed      bool
}

// NewOOMScope 创建一个新的任务级 OOM 归因作用域。
func NewOOMScope() *OOMScope {
	return &OOMScope{}
}

// BindPointer 将 AVCodecContext/AVHWDeviceContext 等底层 C 指针绑定到当前任务作用域。
func (s *OOMScope) BindPointer(ptr unsafe.Pointer) {
	if s == nil || ptr == nil {
		return
	}
	key := uintptr(ptr)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.ptrs = append(s.ptrs, key)
	s.mu.Unlock()

	globalOOMRegistry.mu.Lock()
	globalOOMRegistry.scopes[key] = s
	globalOOMRegistry.mu.Unlock()
}

// UnbindPointer 解除单个指针的归因绑定。
func (s *OOMScope) UnbindPointer(ptr unsafe.Pointer) {
	if s == nil || ptr == nil {
		return
	}
	key := uintptr(ptr)
	globalOOMRegistry.mu.Lock()
	if globalOOMRegistry.scopes[key] == s {
		delete(globalOOMRegistry.scopes, key)
	}
	globalOOMRegistry.mu.Unlock()
}

// Detected 返回当前任务是否观测到归因于本任务的硬件 OOM 日志。
func (s *OOMScope) Detected() bool {
	if s == nil {
		return false
	}
	return s.oomDetected.Load()
}

// Close 释放本任务绑定的全部指针归因记录。
func (s *OOMScope) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ptrs := s.ptrs
	s.ptrs = nil
	s.mu.Unlock()

	if len(ptrs) == 0 {
		return
	}
	globalOOMRegistry.mu.Lock()
	for _, key := range ptrs {
		if globalOOMRegistry.scopes[key] == s {
			delete(globalOOMRegistry.scopes, key)
		}
	}
	globalOOMRegistry.mu.Unlock()
}

func noteHardwareOOMFromClasser(c astiav.Classer, msg string) {
	if !isHardwareOOMMessage(msg) {
		return
	}
	var ptrs []uintptr
	if c != nil {
		if cl := c.Class(); cl != nil {
			if p := cl.UnsafePointer(); p != nil {
				ptrs = append(ptrs, uintptr(p))
			}
			if parent := cl.Parent(); parent != nil {
				if p := parent.UnsafePointer(); p != nil {
					ptrs = append(ptrs, uintptr(p))
				}
			}
		}
	}
	noteHardwareOOMForPointers(ptrs, msg)
}

func noteHardwareOOMForPointers(ptrs []uintptr, msg string) {
	if !isHardwareOOMMessage(msg) {
		return
	}
	matched := false
	if len(ptrs) > 0 {
		globalOOMRegistry.mu.RLock()
		for _, p := range ptrs {
			if scope, ok := globalOOMRegistry.scopes[p]; ok && scope != nil {
				scope.oomDetected.Store(true)
				matched = true
			}
		}
		globalOOMRegistry.mu.RUnlock()
	}
	if !matched {
		globalOOMRegistry.lastUnattributedNs.Store(time.Now().UnixNano())
	}
}

func noteHardwareOOMFromLog(msg string) {
	noteHardwareOOMForPointers(nil, msg)
}

// ClearHardwareOOMLog 仅清除未归因提示（测试或独立单任务工具使用）；并发任务应使用 OOMScope。
func ClearHardwareOOMLog() {
	globalOOMRegistry.lastUnattributedNs.Store(0)
}

func hasRecentUnattributedOOM(now time.Time) bool {
	ts := globalOOMRegistry.lastUnattributedNs.Load()
	if ts <= 0 {
		return false
	}
	delta := now.UnixNano() - ts
	return delta >= 0 && delta <= int64(unattributedOOMWindow)
}

func isHardwareOOMMessage(msg string) bool {
	m := strings.ToLower(strings.TrimSpace(msg))
	if m == "" {
		return false
	}

	if strings.Contains(m, "cuda_error_out_of_memory") ||
		strings.Contains(m, "nv_enc_err_out_of_memory") ||
		strings.Contains(m, "mfx_err_memory_alloc") ||
		strings.Contains(m, "va_status_error_allocation_failed") {
		return true
	}

	oom := strings.Contains(m, "out of memory") ||
		strings.Contains(m, "not enough memory") ||
		strings.Contains(m, "cannot allocate memory")
	if !oom {
		return false
	}

	return strings.Contains(m, "cuda") ||
		strings.Contains(m, "cuvid") ||
		strings.Contains(m, "nvenc") ||
		strings.Contains(m, "qsv") ||
		strings.Contains(m, "vaapi") ||
		strings.Contains(m, "d3d11") ||
		strings.Contains(m, "dxva") ||
		strings.Contains(m, "vram") ||
		strings.Contains(m, "hwframe")
}

// IsHardwareMemoryErrorForScope 判断指定硬件任务错误是否由 GPU 显存不足引起。
// 当 useHardware=false 时一律返回 false，确保软件路径绝不误标为硬件 OOM。
// 当提供任务级 scope 时，只信任显式硬件 OOM 错误或归因到本 scope 的硬件 OOM 日志，
// 避免普通 ENOMEM 或其他并发任务的未归因日志误污染本任务。
func IsHardwareMemoryErrorForScope(scope *OOMScope, useHardware bool, err error) bool {
	if err == nil || !useHardware {
		return false
	}
	if errors.Is(err, ErrHardwareOutOfMemory) {
		return true
	}
	if scope != nil && scope.Detected() {
		return true
	}
	if isHardwareOOMMessage(err.Error()) {
		return true
	}
	if scope == nil {
		return hasRecentUnattributedOOM(time.Now())
	}
	return false
}

// AnnotateHardwareErrorForScope 仅在硬件路径失败且命中本任务 OOM（或未归因短窗）时包装为 ErrHardwareOutOfMemory。
func AnnotateHardwareErrorForScope(scope *OOMScope, useHardware bool, err error) error {
	if err == nil || !useHardware || errors.Is(err, ErrHardwareOutOfMemory) {
		return err
	}
	if IsHardwareMemoryErrorForScope(scope, true, err) {
		return errors.Join(ErrHardwareOutOfMemory, err)
	}
	return err
}

// IsHardwareMemoryError 兼容旧签名：检查错误本身、ENOMEM 或短窗未归因 OOM 提示。
func IsHardwareMemoryError(err error) bool {
	return IsHardwareMemoryErrorForScope(nil, true, err)
}

// AnnotateHardwareError 兼容旧签名：若当前错误伴随 GPU OOM，则包装为 ErrHardwareOutOfMemory。
func AnnotateHardwareError(err error) error {
	return AnnotateHardwareErrorForScope(nil, true, err)
}
