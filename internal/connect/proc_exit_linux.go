//go:build linux

package connect

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitExited blocks until the child pid has exited, without reaping it
// (WNOWAIT): until cmd.Wait its number, and so its process group's, cannot
// name anyone else. False means the caller must learn of the exit from
// cmd.Wait.
func waitExited(pid int) bool {
	for {
		err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
