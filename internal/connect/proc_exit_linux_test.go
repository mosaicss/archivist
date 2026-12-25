//go:build linux

package connect

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// withoutSubreaper lets orphans go to init for this test: a daemon with
// Codex set up in an earlier test made the test process their reaper.
func withoutSubreaper(t *testing.T) {
	t.Helper()
	var on int32
	if err := unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&on)), 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if on == 0 {
		return
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = enableSubreaper() })
}
