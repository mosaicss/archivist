//go:build !windows

package connect

import (
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// (f) killPID leaves a live process alone when the start time differs.
func TestKillPIDChecksStartTime(t *testing.T) {
	c := exec.Command("sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	t.Cleanup(func() { _ = c.Process.Kill(); <-done })
	pid := c.Process.Pid
	start := startTime(pid)
	if start == "" {
		t.Fatal("no start time")
	}
	killPID(procID{pid: pid, start: "Thu Jan  1 00:00:00 1970"})
	killPID(procID{pid: pid, start: ""})
	time.Sleep(200 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("a process with another start time was killed")
	default:
	}
	killPID(procID{pid: pid, start: start})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("matching start time not killed")
	}
}

// startStranger starts a process group (a leader and its child) that no
// session started and that is not a child of this process.
func startStranger(t *testing.T) (leader, child int) {
	t.Helper()
	withoutSubreaper(t)
	file := filepath.Join(t.TempDir(), "stranger")
	if err := exec.Command(testPipeHolder(t), "stranger", file).Run(); err != nil {
		t.Fatal(err)
	}
	pids := readPIDs(t, file, 2)
	return pids[0], pids[1]
}

// A tracked number that now names a stranger (another start time) is left
// alone when the agent exits and when the session is stopped after.
func TestProcSparesStrangerWithTrackedNumber(t *testing.T) {
	leader, child := startStranger(t)
	goFile := filepath.Join(t.TempDir(), "go")
	p, helper := startHolder(t, &syncBuffer{}, "-go", goFile)
	helper()
	p.track([]procID{{pid: leader, start: "Thu Jan 1 00:00:00 1970"}, {pid: child, start: "Thu Jan 1 00:00:00 1970"}})
	if err := exec.Command("touch", goFile).Run(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, p, endBudget)
	p.Kill()
	time.Sleep(200 * time.Millisecond)
	if gone(leader) || gone(child) {
		t.Fatal("a stranger with a tracked number was killed")
	}
}

// The agent's own number, free again once the agent is reaped, may lead a
// stranger's group: no late stop, kill or snapshot touches that group or
// its children.
func TestProcSparesStrangerWithAgentNumber(t *testing.T) {
	leader, child := startStranger(t)
	p, err := StartProc(ProcSpec{Bin: "true", Log: NewLogger(io.Discard)})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, p, endBudget)
	p.cmd.Process.Pid = leader // the kernel gave the number away
	p.Snapshot()
	if got := p.trackedIDs(); len(got) != 0 {
		t.Fatalf("a stranger's children were tracked: %v", got)
	}
	p.Stop(10 * time.Millisecond)
	p.Kill()
	time.Sleep(200 * time.Millisecond)
	if gone(leader) || gone(child) {
		t.Fatal("a stranger with the agent's number was killed")
	}
}

// A helper that left the group and was never seen cannot be told from a
// stranger: it is left alone, and the session still ends.
func TestProcEndsWithUnknownDetachedHolder(t *testing.T) {
	withoutSubreaper(t)
	log := &syncBuffer{}
	p, helper := startHolder(t, log, "-session", "-lines", "3")
	lines := collect(p)
	pid := helper()
	waitDone(t, p, endBudget)
	checkLines(t, <-lines, 3)
	p.Kill()
	if gone(pid) {
		t.Fatal("a process nobody can attribute to the session was killed")
	}
	if !strings.Contains(log.String(), "output still open") || strings.Contains(log.String(), "reader stopped") {
		t.Fatalf("log %q", log.String())
	}
}
