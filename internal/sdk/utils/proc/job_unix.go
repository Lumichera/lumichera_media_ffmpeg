//go:build linux || darwin || freebsd || openbsd || netbsd

package proc

import (
	"errors"
	"fmt"
	"log"
	"os/exec"
	"sync"
	"syscall"
)

// Supported 报告当前平台是否具备进程树隔离与整组回收能力。
func Supported() bool { return true }

// Job 在 Unix 平台基于独立进程组（Setpgid）实现进程树清理。
// 生命周期要求：
//   - 在组长进程被 cmd.Wait() 回收之前调用 Terminate()/Close() 或 WaitBeforeReap()，
//     趁组长仍存活或处于僵尸态（PID/PGID 不会被内核复用）结束整个进程组（含残留子进程）。
//   - 组长被 cmd.Wait() 回收后调用 MarkReaped()，将 pgid 置 0，此后不再向该 pgid 发送信号，
//     彻底避免 PID 复用后误杀无关进程组。
type Job struct {
	mu           sync.Mutex
	pgid         int
	pidfd        int
	waiters      int
	closePending bool

	// 允许单元测试注入，生产环境使用真实系统调用。
	killFn func(pid int, sig syscall.Signal) error
	waitFn func(pid, pidfd int) error
}

// NewKillOnCloseJob 创建 Unix 进程组管理器。
func NewKillOnCloseJob() (*Job, error) { return &Job{pidfd: -1}, nil }

// Prepare 在 cmd.Start() 前配置 Setpgid=true，使子进程成为新进程组组长（pgid == pid）。
func (j *Job) Prepare(cmd *exec.Cmd) {
	if j == nil || cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// Assign 在 cmd.Start() 后核验子进程确实位于自身独立的进程组（pgid == pid），
// 确保后续 Terminate/Close 绝不会向宿主自身进程组发送信号。
// Linux 平台同时尝试打开 pidfd 以无竞态等待组长退出。
func (j *Job) Assign(cmd *exec.Cmd) error {
	if j == nil {
		return errors.New("job is nil")
	}
	if cmd == nil || cmd.Process == nil {
		return errors.New("process is not started")
	}
	pid := cmd.Process.Pid
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return fmt.Errorf("getpgid(%d): %w", pid, err)
	}
	if pgid != pid {
		return fmt.Errorf("process %d is not its own process group leader (pgid=%d)", pid, pgid)
	}
	pidfd := openLeaderHandle(pid)
	j.mu.Lock()
	if j.pidfd >= 0 {
		closeLeaderHandle(j.pidfd)
	}
	j.pgid = pgid
	j.pidfd = pidfd
	j.closePending = false
	j.mu.Unlock()
	return nil
}

// WaitBeforeReap 在不回收组长进程的前提下等待其退出（保持僵尸态，PID/PGID 不可被复用），
// 并在返回供 cmd.Wait() 回收之前立即结束进程组内所有残留子进程并撤防 pgid。
func (j *Job) WaitBeforeReap() {
	if j == nil {
		return
	}
	j.mu.Lock()
	pgid := j.pgid
	pidfd := j.pidfd
	waitFn := j.waitFn
	if pgid <= 0 {
		j.mu.Unlock()
		return
	}
	j.waiters++
	j.mu.Unlock()

	if waitFn == nil {
		waitFn = waitLeaderNoReap
	}
	if waitErr := waitFn(pgid, pidfd); waitErr == nil {
		// 仅在确认组长已退出但尚未被 cmd.Wait() 回收（僵尸态）时向整组发 SIGKILL，
		// 清理残留后代进程并清零 pgid；若等待失败（如内核不支持或 fd 耗尽），绝不误杀仍在运行的组长。
		_ = j.killGroup()
	} else {
		log.Printf("proc: wait before reap pid %d failed (skipping pre-reap group kill): %v", pgid, waitErr)
	}

	j.mu.Lock()
	j.waiters--
	if j.closePending && j.waiters == 0 && j.pidfd >= 0 {
		closeLeaderHandle(j.pidfd)
		j.pidfd = -1
		j.closePending = false
	}
	j.mu.Unlock()
}

// MarkReaped 在组长进程已被 cmd.Wait() 回收后调用，立即撤防 pgid 并释放 pidfd，
// 防止后续重复调用 Terminate()/Close() 对可能已被系统复用的 PID 发送信号。
func (j *Job) MarkReaped() {
	if j == nil {
		return
	}
	j.mu.Lock()
	j.pgid = 0
	j.releasePidfdLocked()
	j.mu.Unlock()
}

// Terminate 向已确认归属的进程组发送 SIGKILL（幂等，组已退出时忽略 ESRCH）。
func (j *Job) Terminate() error {
	return j.killGroup()
}

// Close 清理同组残留后代进程并释放句柄（幂等，组已退出时忽略 ESRCH）。
func (j *Job) Close() error {
	err := j.killGroup()
	j.mu.Lock()
	j.releasePidfdLocked()
	j.mu.Unlock()
	return err
}

func (j *Job) releasePidfdLocked() {
	if j.pidfd < 0 {
		return
	}
	if j.waiters > 0 {
		j.closePending = true
		return
	}
	closeLeaderHandle(j.pidfd)
	j.pidfd = -1
	j.closePending = false
}

func (j *Job) killGroup() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pgid <= 0 {
		return nil
	}
	killFn := j.killFn
	if killFn == nil {
		killFn = syscall.Kill
	}
	if err := killFn(-j.pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		// 非 ESRCH 错误保留 pgid，允许调用方重试。
		return err
	}
	j.pgid = 0
	return nil
}
