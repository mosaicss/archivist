//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// detach puts c in its own process group, or its own session.
func detach(c *exec.Cmd, session bool) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: !session, Setsid: session}
}
