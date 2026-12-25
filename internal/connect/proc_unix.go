//go:build !windows

package connect

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	sigTerm = syscall.SIGTERM
	sigKill = syscall.SIGKILL
)

// Supported reports whether harness supervision works on this platform.
func Supported() bool { return true }

func setProcessGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func signalGroup(pgid int, sig syscall.Signal) {
	_ = syscall.Kill(-pgid, sig)
}

// treeNeedsLeader: a process group is named by its leader's number, which
// the kernel may give away once the leader is reaped, so the group is
// tested and signalled only before that.
const treeNeedsLeader = true

// procTree is the process group itself on Unix: the child leads its own
// group (Setpgid), so the group id is its pid.
type procTree struct{}

// attachProc has nothing to attach on Unix (the group exists at start).
func attachProc(*exec.Cmd) (procTree, error) { return procTree{}, nil }

// alive reports whether any process remains in the child's group.
func (procTree) alive(pgid int) bool { return groupAlive(pgid) }

// signal sends sig to the child's group.
func (procTree) signal(pgid int, sig syscall.Signal) { signalGroup(pgid, sig) }

// release is a no-op on Unix.
func (procTree) release() {}

// groupAlive reports whether any process remains in group pgid.
func groupAlive(pgid int) bool {
	return syscall.Kill(-pgid, 0) == nil
}

// procID names a process by pid and start time, so a pid reused by an
// unrelated process after the snapshot is never signalled.
type procID struct {
	pid   int
	start string // ps lstart
}

// killPID SIGKILLs id only while that pid still has the recorded start time.
func killPID(id procID) {
	if id.pid <= 1 || id.start == "" {
		return
	}
	if startTime(id.pid) != id.start {
		return
	}
	_ = syscall.Kill(id.pid, syscall.SIGKILL)
}

// startTime is the process start time as ps prints lstart ("" if gone).
func startTime(pid int) string {
	out, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// liveIDs is every current process identity (pid and start time) from one
// ps call; nil when ps fails.
func liveIDs() map[procID]bool {
	out, err := exec.Command("ps", "-A", "-o", "pid=,lstart=").Output()
	if err != nil {
		return nil
	}
	live := map[procID]bool{}
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil {
			live[procID{pid: pid, start: strings.Join(f[1:], " ")}] = true
		}
	}
	return live
}

// descendants lists every live descendant of root (any process group) with
// its start time, via ps so it works on Linux and macOS. Errors yield nil.
func descendants(root int) []procID {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,lstart=").Output()
	if err != nil {
		return nil
	}
	children := map[int][]procID{}
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			children[ppid] = append(children[ppid], procID{pid: pid, start: strings.Join(f[2:], " ")})
		}
	}
	var res []procID
	queue := []int{root}
	seen := map[int]bool{root: true}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, c := range children[n] {
			if !seen[c.pid] {
				seen[c.pid] = true
				res = append(res, c)
				queue = append(queue, c.pid)
			}
		}
	}
	return res
}

// psEntry is one row of a full process table snapshot.
type psEntry struct {
	pid, ppid, pgid int
	stat            string
	id              procID
}

// psTable snapshots every process with its parent, group, state and start
// time (the procID identity used against pid reuse). Errors yield nil.
func psTable() []psEntry {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,lstart=").Output()
	if err != nil {
		return nil
	}
	var res []psEntry
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		res = append(res, psEntry{pid: pid, ppid: ppid, pgid: pgid, stat: f[3],
			id: procID{pid: pid, start: strings.Join(f[4:], " ")}})
	}
	return res
}

// helpers finds, in one process table, what the session still has running:
// the members of the child's group (only while the child is unreaped),
// tracked processes that still are who they were, and every descendant of
// those. Tracked processes that are gone are forgotten.
//
// Known limit: a helper that left the group between two snapshots and lost
// its parent carries nothing that ties it to the session. It cannot be told
// from a stranger, so it is left alone.
func (p *Proc) helpers() []procID {
	p.reapMu.Lock()
	table, reaped := psTable(), p.reaped
	p.reapMu.Unlock()
	if table == nil {
		return p.trackedIDs()
	}
	leader := p.PID()
	children := map[int][]psEntry{}
	live := map[procID]bool{}
	for _, e := range table {
		children[e.ppid] = append(children[e.ppid], e)
		live[e.id] = true
	}
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	for id := range p.tracked {
		if !live[id] {
			delete(p.tracked, id)
		}
	}
	var res []procID
	seen := map[int]bool{}
	var add func(e psEntry)
	add = func(e psEntry) {
		if seen[e.pid] {
			return
		}
		seen[e.pid] = true
		res = append(res, e.id)
		for _, c := range children[e.pid] {
			add(c)
		}
	}
	for _, e := range table {
		if !reaped && e.pid == leader {
			continue // the child itself, which cmd.Wait reaps
		}
		if p.tracked[e.id] || !reaped && e.pgid == leader {
			add(e)
		}
	}
	for _, id := range res {
		p.tracked[id] = true
	}
	return res
}
