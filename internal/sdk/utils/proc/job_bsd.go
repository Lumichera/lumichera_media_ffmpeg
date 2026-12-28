//go:build darwin || freebsd || openbsd || netbsd

package proc

import (
	"errors"

	"golang.org/x/sys/unix"
)

func openLeaderHandle(_ int) int { return -1 }

func closeLeaderHandle(_ int) {}

// waitLeaderNoReap 使用 kqueue(EVFILT_PROC, NOTE_EXIT) 等待组长进程退出但不回收僵尸态。
// 若注册时返回 ESRCH，说明组长已退出并处于僵尸态，返回 nil 允许调用方清理残留子进程；
// 其他错误（如 EMFILE）原样返回，避免误杀仍在健康运行的组长进程。
func waitLeaderNoReap(pid, _ int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)

	change := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	for {
		_, err := unix.Kevent(kq, change, nil, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		if err != nil {
			return err
		}
		break
	}

	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, nil, events, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
}
