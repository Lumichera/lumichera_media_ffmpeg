package utils

import (
	"errors"
	"testing"
	"unsafe"

	"lumichera_media_ffmpeg/internal/ffmpeg/astiav"
)

func TestOOMScopeIsolatesConcurrentTasks(t *testing.T) {
	ClearHardwareOOMLog()

	var dummyA, dummyB int
	scopeA := NewOOMScope()
	defer scopeA.Close()
	scopeB := NewOOMScope()
	defer scopeB.Close()

	ptrA := unsafe.Pointer(&dummyA)
	ptrB := unsafe.Pointer(&dummyB)
	scopeA.BindPointer(ptrA)
	scopeB.BindPointer(ptrB)

	noteHardwareOOMForPointers([]uintptr{uintptr(ptrA)}, "CUDA_ERROR_OUT_OF_MEMORY: out of memory")

	if !scopeA.Detected() {
		t.Fatal("expected scopeA to detect OOM")
	}
	if scopeB.Detected() {
		t.Fatal("expected scopeB NOT to be contaminated by scopeA OOM")
	}

	genericErr := errors.New("generic external error")
	if !IsHardwareMemoryErrorForScope(scopeA, true, genericErr) {
		t.Fatal("expected scopeA hardware error to be classified as hardware OOM")
	}
	if IsHardwareMemoryErrorForScope(scopeB, true, genericErr) {
		t.Fatal("expected scopeB hardware error NOT to be classified as hardware OOM")
	}

	// 软件路径一律不得被标记为硬件 OOM
	if IsHardwareMemoryErrorForScope(scopeA, false, genericErr) {
		t.Fatal("software path must never be classified as hardware OOM")
	}
	swAnnotated := AnnotateHardwareErrorForScope(scopeA, false, genericErr)
	if errors.Is(swAnnotated, ErrHardwareOutOfMemory) {
		t.Fatal("software path error must not be wrapped with ErrHardwareOutOfMemory")
	}
}

func TestUnattributedOOMHintOnlyAppliesToUnscopedHardwareError(t *testing.T) {
	ClearHardwareOOMLog()
	// cuvid 非 OOM 错误（例如 CUDA_ERROR_INVALID_VALUE）不得误判为显存不足。
	noteHardwareOOMFromLog("cuvid decode callback error: CUDA_ERROR_INVALID_VALUE")
	if IsHardwareMemoryErrorForScope(nil, true, errors.New("external error")) {
		t.Fatal("non-OOM cuvid decode callback error must not be classified as GPU OOM")
	}

	// 普通 ENOMEM 不得误判为 GPU 显存不足。
	if IsHardwareMemoryErrorForScope(nil, true, astiav.ErrEnomem) {
		t.Fatal("generic ENOMEM must not be classified as GPU OOM")
	}

	// 真实的未归因 GPU OOM 日志：不能污染软件路径，也不能污染已有独立 OOMScope 的其他并发任务。
	noteHardwareOOMFromLog("CUDA_ERROR_OUT_OF_MEMORY: out of memory")
	if IsHardwareMemoryErrorForScope(nil, false, errors.New("software fail")) {
		t.Fatal("unattributed OOM must not affect software path")
	}
	otherScope := NewOOMScope()
	defer otherScope.Close()
	if IsHardwareMemoryErrorForScope(otherScope, true, errors.New("external error")) {
		t.Fatal("unattributed OOM must not contaminate another scoped hardware task")
	}
	if !IsHardwareMemoryErrorForScope(nil, true, errors.New("external error")) {
		t.Fatal("expected unattributed GPU OOM within window to annotate legacy unscoped hardware failure")
	}
	ClearHardwareOOMLog()
}
