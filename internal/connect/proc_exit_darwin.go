//go:build darwin

package connect

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitExited blocks until the child pid has exited, without reaping it:
// until cmd.Wait its number, and so its process group's, cannot name anyone
// else. waitid is unreliable on macOS (golang/go#19314), so a kqueue
// reports the exit. False means the caller must learn of it from cmd.Wait.
func waitExited(pid int) bool {
	for {
		exited, err := exitEvent(pid)
		if err != nil {
			return false
		}
		if exited {
			return true
		}
	}
}

// exitEvent waits up to one second for pid's exit on a fresh kqueue. The
// event is edge triggered, so one lost while attaching never comes; the
// next attach then finds a finished process (ESRCH), which for an unreaped
// child of ours means it has exited.
func exitEvent(pid int) (bool, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(kq) }()
	unix.CloseOnExec(kq)
	change := unix.Kevent_t{Fflags: unix.NOTE_EXIT}
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	events := make([]unix.Kevent_t, 1)
	n, err := unix.Kevent(kq, []unix.Kevent_t{change}, events, &unix.Timespec{Sec: 1})
	switch {
	case errors.Is(err, unix.ESRCH):
		return true, nil
	case errors.Is(err, unix.EINTR):
		return false, nil
	case err != nil:
		return false, err
	case n == 0:
		return false, nil
	case events[0].Flags&unix.EV_ERROR != 0:
		if errno := unix.Errno(events[0].Data); errno != unix.ESRCH {
			return false, errno
		}
		return true, nil
	}
	return events[0].Fflags&unix.NOTE_EXIT != 0, nil
}
