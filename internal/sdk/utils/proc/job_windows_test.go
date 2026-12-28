//go:build windows

package proc

import (
	"os/exec"
	"sync"
	"testing"
)

func TestWindowsJobAssignRejectsClosedHandle(t *testing.T) {
	job, err := NewKillOnCloseJob()
	if err != nil {
		t.Fatalf("NewKillOnCloseJob: %v", err)
	}
	if err := job.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cmd := exec.Command("cmd.exe", "/c", "exit", "0")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = cmd.Wait() }()

	if err := job.Assign(cmd); err == nil {
		t.Fatal("expected Assign on closed job to return error")
	}
}

func TestWindowsJobAssignAndConcurrentCloseRaceFree(t *testing.T) {
	for i := 0; i < 5; i++ {
		job, err := NewKillOnCloseJob()
		if err != nil {
			t.Fatalf("NewKillOnCloseJob: %v", err)
		}
		cmd := exec.Command("cmd.exe", "/c", "ping", "-n", "10", "127.0.0.1")
		job.Prepare(cmd)
		if err := cmd.Start(); err != nil {
			_ = job.Close()
			t.Fatalf("Start: %v", err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = job.Assign(cmd)
		}()
		go func() {
			defer wg.Done()
			_ = job.Terminate()
		}()
		wg.Wait()

		// 若 Terminate 先于 Assign 关闭了句柄，进程仍处于挂起态，兜底强杀并回收。
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = job.Close()
	}
}

func TestWindowsJobTerminateKillsProcess(t *testing.T) {
	job, err := NewKillOnCloseJob()
	if err != nil {
		t.Fatalf("NewKillOnCloseJob: %v", err)
	}
	defer func() { _ = job.Close() }()

	cmd := exec.Command("cmd.exe", "/c", "ping", "-n", "30", "127.0.0.1")
	job.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := job.Assign(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("Assign: %v", err)
	}
	if err := job.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	// Job.Terminate 应使 cmd 立即退出。
	_ = cmd.Wait()
}
