//go:build linux

package proc

import (
	"errors"

	"golang.org/x/sys/unix"
)

func openLeaderHandle(pid int) int {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1
	}
	return fd
}

func closeLeaderHandle(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

// waitLeaderNoReap 使用 waitid(WEXITED|WNOWAIT) 等待组长退出但不回收僵尸态，
// 优先使用 pidfd 消除 PID 竞态；在 Linux 5.3 等支持 pidfd_open 但不支持 P_PIDFD waitid
// 的内核上遇到 EINVAL/ENOSYS 时回退到 P_PID（此时组长尚未被回收，PID 不会被复用）。
func waitLeaderNoReap(pid, pidfd int) error {
	var info unix.Siginfo
	usePidfd := pidfd >= 0
	for {
		var err error
		if usePidfd {
			err = unix.Waitid(unix.P_PIDFD, pidfd, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
				usePidfd = false
				continue
			}
		} else {
			err = unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}
