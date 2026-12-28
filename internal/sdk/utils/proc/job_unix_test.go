//go:build linux || darwin || freebsd || openbsd || netbsd

package proc

import (
	"bufio"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUnixJobWaitBeforeReapKillsGrandchildAndDisarmsAfterReap(t *testing.T) {
	job, err := NewKillOnCloseJob()
	if err != nil {
		t.Fatalf("NewKillOnCloseJob: %v", err)
	}

	// 启动一个立即拉起长驻子进程（sleep 60）然后自行退出的组长进程，
	// 模拟优雅退出后仍留有孤儿子进程的场景。
	cmd := exec.Command("sh", "-c", "sleep 60 >/dev/null 2>&1 & echo $!; exit 0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	job.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := job.Assign(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("Assign: %v", err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = job.Terminate()
		_ = cmd.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || grandchildPID <= 0 {
		_ = job.Terminate()
		_ = cmd.Wait()
		t.Fatalf("invalid grandchild pid %q: %v", line, err)
	}

	// 1. 先不回收组长，等待组长退出并在回收前结束整组（杀死残留的 sleep 60）。
	job.WaitBeforeReap()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cmd.Wait: %v", err)
	}
	job.MarkReaped()

	// 2. 验证残留子进程已被结束（不再存活）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(grandchildPID, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(grandchildPID, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
		t.Fatalf("grandchild pid %d still alive after WaitBeforeReap + Wait (err=%v)", grandchildPID, err)
	}

	// 3. 验证组长已被回收并撤防后，后续 Terminate/Close 绝不再调用 kill(-pgid)。
	called := 0
	job.killFn = func(pid int, sig syscall.Signal) error {
		called++
		return nil
	}
	if err := job.Terminate(); err != nil {
		t.Fatalf("Terminate after reap: %v", err)
	}
	if err := job.Close(); err != nil {
		t.Fatalf("Close after reap: %v", err)
	}
	if called != 0 {
		t.Fatalf("kill must not be called after MarkReaped, got %d calls", called)
	}
}

func TestUnixJobKillGroupRetainsPgidOnNonESRCHError(t *testing.T) {
	job, err := NewKillOnCloseJob()
	if err != nil {
		t.Fatalf("NewKillOnCloseJob: %v", err)
	}
	job.pgid = 42424

	calls := 0
	job.killFn = func(pid int, sig syscall.Signal) error {
		calls++
		if pid != -42424 || sig != syscall.SIGKILL {
			t.Fatalf("unexpected kill args: pid=%d sig=%v", pid, sig)
		}
		if calls == 1 {
			return syscall.EPERM
		}
		return nil
	}

	if err := job.Terminate(); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("first Terminate err = %v, want EPERM", err)
	}
	if job.pgid != 42424 {
		t.Fatalf("pgid must be retained on non-ESRCH error, got %d", job.pgid)
	}
	if err := job.Terminate(); err != nil {
		t.Fatalf("second Terminate err = %v, want nil", err)
	}
	if job.pgid != 0 {
		t.Fatalf("pgid must be cleared after successful kill, got %d", job.pgid)
	}
}

func TestUnixJobWaitBeforeReapDoesNotKillWhenWaitFails(t *testing.T) {
	job, err := NewKillOnCloseJob()
	if err != nil {
		t.Fatalf("NewKillOnCloseJob: %v", err)
	}
	job.pgid = 51515

	killCalls := 0
	job.killFn = func(pid int, sig syscall.Signal) error {
		killCalls++
		return nil
	}
	job.waitFn = func(pid, pidfd int) error {
		return syscall.EMFILE
	}

	// 等待失败（例如 fd 耗尽或内核不支持）时，绝不能误杀仍在健康运行的进程组。
	job.WaitBeforeReap()
	if killCalls != 0 {
		t.Fatalf("killFn called %d times on wait error, want 0", killCalls)
	}
	if job.pgid != 51515 {
		t.Fatalf("pgid = %d after failed wait, want 51515 preserved", job.pgid)
	}

	// 当等待成功返回 nil（确认组长已退出为僵尸态）时，应清理进程组并清零 pgid。
	job.waitFn = func(pid, pidfd int) error {
		return nil
	}
	job.WaitBeforeReap()
	if killCalls != 1 {
		t.Fatalf("killFn called %d times after wait succeeded, want 1", killCalls)
	}
	if job.pgid != 0 {
		t.Fatalf("pgid = %d after successful wait+kill, want 0", job.pgid)
	}
}
