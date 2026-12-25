package connect

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// endBudget is how soon a session must end after its agent exits, whoever
// still holds the agent's output.
const endBudget = 5 * time.Second

func startHolder(t *testing.T, log *syncBuffer, args ...string) (p *Proc, helperPID func() int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	p, err := StartProc(ProcSpec{Bin: testPipeHolder(t), Args: append([]string{"agent", "-pid", pidFile}, args...),
		Env: os.Environ(), Log: NewLogger(log)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Kill() })
	return p, func() int { return readPIDs(t, pidFile, 1)[0] }
}

// readPIDs waits for a pid file with n numbers; those processes are killed
// when the test ends.
func readPIDs(t *testing.T, path string, n int) []int {
	t.Helper()
	var pids []int
	waitFor(t, 15*time.Second, path, func() bool {
		b, err := os.ReadFile(path)
		return err == nil && len(strings.Fields(string(b))) == n
	})
	b, _ := os.ReadFile(path)
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
		t.Cleanup(func() {
			if q, err := os.FindProcess(pid); err == nil {
				_ = q.Kill()
			}
		})
	}
	return pids
}

// collect reads every line until Lines closes.
func collect(p *Proc) <-chan []string {
	out := make(chan []string, 1)
	go func() {
		var got []string
		for l := range p.Lines() {
			got = append(got, string(l))
		}
		out <- got
	}()
	return out
}

func waitDone(t *testing.T, p *Proc, budget time.Duration) {
	t.Helper()
	select {
	case <-p.Done():
	case <-time.After(budget):
		t.Fatalf("Done not closed %s after the agent exited", budget)
	}
}

func checkLines(t *testing.T, got []string, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("%d lines, want %d", len(got), n)
	}
	for i, l := range got {
		if !strings.HasPrefix(l, "line "+strconv.Itoa(i)+" ") && l != "line "+strconv.Itoa(i) {
			t.Fatalf("line %d is %.40q", i, l)
		}
	}
}

// The agent exits while a helper holds its stdout and stderr: the session
// ends, the helper goes, and the exit error stays the agent's own.
func TestProcEndsWhenHelperHoldsOutput(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run("exit "+strconv.Itoa(code), func(t *testing.T) {
			p, helper := startHolder(t, &syncBuffer{}, "-lines", "3", "-exit", strconv.Itoa(code))
			lines := collect(p)
			pid := helper()
			waitDone(t, p, endBudget)
			checkLines(t, <-lines, 3)
			waitFor(t, endBudget, "helper gone", func() bool { return gone(pid) })
			var ee *exec.ExitError
			switch err := p.ExitErr(); {
			case code == 0 && err != nil:
				t.Fatalf("exit error %v, want none", err)
			case code != 0 && (!errors.As(err, &ee) || ee.ExitCode() != code):
				t.Fatalf("exit error %v, want code %d", err, code)
			}
		})
	}
}

// A helper in another process group that a snapshot saw goes with the
// session (on Windows the job holds it anyway).
func TestProcEndsSnapshottedHelperInOtherGroup(t *testing.T) {
	withoutSubreaper(t) // only the snapshot may find the helper
	goFile := filepath.Join(t.TempDir(), "go")
	p, helper := startHolder(t, &syncBuffer{}, "-group", "-go", goFile)
	lines := collect(p)
	pid := helper()
	p.Snapshot()
	if gone(pid) {
		t.Fatal("the helper ended before the agent")
	}
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitDone(t, p, endBudget)
	checkLines(t, <-lines, 1)
	waitFor(t, endBudget, "helper gone", func() bool { return gone(pid) })
}

// The agent's last words reach a session that is slow to read them: the
// waits for the helper's end never count time spent handing over a line.
func TestProcSlowReaderGetsEveryLine(t *testing.T) {
	const n = 400
	p, _ := startHolder(t, &syncBuffer{}, "-lines", strconv.Itoa(n), "-width", "200")
	time.Sleep(3 * time.Second)
	var got []string
	for l := range p.Lines() {
		got = append(got, string(l))
		if len(got)%100 == 0 {
			time.Sleep(700 * time.Millisecond)
		}
	}
	checkLines(t, got, n)
	waitDone(t, p, endBudget)
}

// A helper also holds the agent's stdin, and the session is blocked writing
// to it, so it reads no lines: the exit frees the write, and then the
// session ends.
func TestProcExitFreesBlockedWrite(t *testing.T) {
	const n = 200 // more than Lines buffers
	goFile := filepath.Join(t.TempDir(), "go")
	p, helper := startHolder(t, &syncBuffer{}, "-stdin", "-lines", strconv.Itoa(n), "-go", goFile)
	helper()
	wrote := make(chan error, 1)
	go func() { wrote <- p.WriteJSON(strings.Repeat("x", 4<<20)) }()
	select {
	case err := <-wrote:
		t.Fatalf("the write did not block: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exited := time.Now()
	select {
	case err := <-wrote:
		if err == nil {
			t.Fatal("a write nobody read succeeded")
		}
	case <-time.After(endBudget):
		t.Fatalf("the write still blocks %s after the agent exited", endBudget)
	}
	checkLines(t, <-collect(p), n)
	waitDone(t, p, endBudget-time.Since(exited))
}

// The fake Claude exits while a helper still holds its output: the session
// reports its end within endBudget and the helper is gone, both for a
// helper in Claude's group and for one in its own group that the periodic
// snapshot saw (taken for every Claude session, Codex set up or not).
func TestSessionEndsWhenHelperHoldsOutput(t *testing.T) {
	withoutSubreaper(t) // only the snapshot may find the second helper
	h := newHarness(t, nil)
	h.start()
	holder := filepath.Join(h.home, ".fakeclaude", "holder.pid")

	sid := h.startSession("echo hello")
	h.waitFinishes(sid, 1)
	h.message(sid, "exitholder")
	pid := readPIDs(t, holder, 1)[0]
	h.waitFailed(sid, endBudget)
	waitFor(t, endBudget, "helper gone", func() bool { return gone(pid) })
	if errs := h.errorTexts(sid); len(errs) != 1 || !strings.Contains(errs[0], "Claude Code exited before the turn finished") {
		t.Fatalf("errors %v", errs)
	}

	if err := os.Remove(holder); err != nil {
		t.Fatal(err)
	}
	sid2 := h.startSession("spawnholder")
	h.waitFinishes(sid2, 1)
	pid2 := readPIDs(t, holder, 1)[0]
	time.Sleep(codexSnapshotEvery + 2*time.Second)
	if gone(pid2) {
		t.Fatal("the helper ended before the agent")
	}
	h.message(sid2, "exit")
	h.waitFailed(sid2, 2*endBudget) // the message still has to reach Claude
	waitFor(t, endBudget, "helper gone", func() bool { return gone(pid2) })
}

func (h *harness) waitFailed(sid string, budget time.Duration) {
	h.t.Helper()
	waitFor(h.t, budget, "failed status", func() bool { return slices.Contains(h.relay.statuses(sid), "failed") })
}
