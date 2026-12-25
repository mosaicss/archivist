package connect

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// maxLine bounds one stdout frame from a harness (stream-json lines carry
// whole tool results). A var so tests can shorten it.
var maxLine = 32 << 20

// ProcSpec describes one harness child. Bin and Args are fixed by the
// adapter; nothing in them comes from the relay.
type ProcSpec struct {
	Bin  string
	Args []string
	Env  []string
	Dir  string
	Log  *Logger
}

// Proc is a supervised harness child in its own process group.
type Proc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	log   *Logger

	wmu    sync.Mutex
	lines  chan []byte
	quit   chan struct{}
	qOnce  sync.Once
	done   chan struct{}
	exitMu sync.Mutex
	exit   error
	stopMu sync.Mutex

	inMu     sync.Mutex
	inClosed bool

	trackMu sync.Mutex
	tracked map[procID]bool // every descendant seen (snapshots), for the stop sweep

	// reapMu orders every use of the child's number against its reaping: on
	// Unix the number (and its group's) may name a stranger afterwards.
	reapMu sync.Mutex
	reaped bool

	// outClosed is set before the exit path closes the read ends itself.
	outClosed atomic.Bool
	handing   stopwatch // time the stdout reader spent handing lines over

	// tree contains the child's process tree where the platform can (the
	// Windows job, Story 78.34); on Unix the process group does that.
	tree procTree
}

// procRegistry holds the live harness children. A child is registered under
// the lock while it starts and leaves only after os/exec reaped it, so the
// orphan sweep never mistakes a harness for an orphan it may reap.
var procRegistry = struct {
	mu   sync.Mutex
	live map[int]*Proc
}{live: map[int]*Proc{}}

// ErrUnsupportedPlatform is returned where process groups are unavailable.
var ErrUnsupportedPlatform = errors.New("archivist connect does not supervise harness processes on this platform yet")

// StartProc spawns the child with its own process group, drains stderr on
// its own goroutine (scrubbed into the log) and reads stdout lines.
func StartProc(spec ProcSpec) (*Proc, error) {
	cmd := exec.Command(spec.Bin, spec.Args...)
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
	if err := setProcessGroup(cmd); err != nil {
		return nil, err
	}
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Our own pipes, not StdoutPipe: cmd.Wait closes those, and the exit
	// path reads on after the child exited.
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, stderrW, err := os.Pipe()
	if err != nil {
		closeAll(stdin, stdout, stdoutW)
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	procRegistry.mu.Lock()
	if err := cmd.Start(); err != nil {
		procRegistry.mu.Unlock()
		closeAll(stdin, stdout, stdoutW, stderr, stderrW)
		return nil, err
	}
	closeAll(stdoutW, stderrW) // the child has its own copies
	tree, err := attachProc(cmd)
	if err != nil {
		// The child was killed before it ran; reap it and close the pipes.
		procRegistry.mu.Unlock()
		_ = cmd.Wait()
		closeAll(stdout, stderr)
		return nil, err
	}
	p := &Proc{cmd: cmd, stdin: stdin, log: spec.Log, lines: make(chan []byte, 64),
		quit: make(chan struct{}), done: make(chan struct{}), tracked: map[procID]bool{}, tree: tree}
	procRegistry.live[cmd.Process.Pid] = p
	procRegistry.mu.Unlock()

	var drain sync.WaitGroup
	drain.Add(2)
	go func() {
		defer drain.Done()
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		logged := 0
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if logged < 200 {
				p.log.Printf("harness stderr: %s", truncateString(line, 2000))
				logged++
			}
		}
		_, _ = io.Copy(io.Discard, stderr)
	}()
	go func() {
		defer drain.Done()
		defer close(p.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, min(1<<20, maxLine)), maxLine)
		for sc.Scan() {
			b := sc.Bytes()
			if len(strings.TrimSpace(string(b))) == 0 {
				continue
			}
			line := append([]byte(nil), b...)
			p.handing.start()
			select {
			case p.lines <- line:
			case <-p.quit:
			}
			p.handing.stop()
		}
		if err := sc.Err(); err != nil && !p.outClosed.Load() {
			// A frame over maxLine (or a read error) ends the stream; the child
			// would otherwise run on unread, so end its group and let the exit
			// path settle the session.
			p.log.Printf("harness stdout reader stopped: %v; terminating claude", err)
			// Snapshot first: descendants in other groups could keep the pipe
			// open (Done would never close) and are reparented after the kill.
			tracked := p.descendants()
			p.signalTree(sigKill)
			for _, id := range tracked {
				killPID(id)
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	drained := make(chan struct{})
	go func() { drain.Wait(); close(drained) }()
	go p.superviseExit(drained, stdout, stderr)
	return p, nil
}

func closeAll(cs ...io.Closer) {
	for _, c := range cs {
		_ = c.Close()
	}
}

// drainBudget is how long the readers may take to reach the end of the
// output after the child exited, before and again after its helpers were
// ended. Handing lines to a slow session does not count.
const drainBudget = time.Second

// superviseExit settles the child's exit. A helper program may hold the
// child's output open for as long as it likes, so the exit is noticed on
// its own, not by the output's end; then what the child wrote is
// delivered, its helpers are ended, and only then is it reaped.
func (p *Proc) superviseExit(drained <-chan struct{}, stdout, stderr io.Closer) {
	unreaped := waitExited(p.PID())
	var err error
	if !unreaped {
		err = p.cmd.Wait()
		p.reapMu.Lock()
		p.reaped = true
		p.reapMu.Unlock()
	}
	// A helper may hold stdin too: free a session blocked writing to it, or it
	// never gets to read the last lines. Not CloseStdin, which waits for wmu
	// behind that very write.
	_ = p.stdin.Close()
	p.awaitDrained(drained)
	p.endHelpers()
	if !p.awaitDrained(drained) {
		p.log.Printf("harness pid %d exited with its output still open in a process this session cannot name; closing it", p.PID())
		p.outClosed.Store(true)
	}
	closeAll(stdout, stderr)
	<-drained // the reader may still be handing over the last lines
	if unreaped {
		p.reapMu.Lock()
		err = p.cmd.Wait()
		p.reaped = true
		p.reapMu.Unlock()
	}
	// Whatever is left of the tree ends with the child (Windows job).
	p.tree.release()
	procRegistry.mu.Lock()
	if pid := p.PID(); procRegistry.live[pid] == p {
		delete(procRegistry.live, pid)
	}
	procRegistry.mu.Unlock()
	p.exitMu.Lock()
	p.exit = err
	p.exitMu.Unlock()
	close(p.done)
}

// awaitDrained waits up to drainBudget for the readers to reach the end of
// the output, not counting the time the stdout reader is blocked handing a
// line to the session.
func (p *Proc) awaitDrained(drained <-chan struct{}) bool {
	began, handed := time.Now(), p.handing.total()
	for {
		left := drainBudget - (time.Since(began) - (p.handing.total() - handed))
		if left <= 0 {
			return false
		}
		select {
		case <-drained:
			return true
		case <-time.After(max(left, 10*time.Millisecond)):
		}
	}
}

// endHelpers kills what the exited child left running: its group (while
// the child is unreaped) or job, and by number and start time every helper
// known to be this session's.
func (p *Proc) endHelpers() {
	ids := p.helpers()
	p.signalTree(sigKill)
	for _, id := range ids {
		killPID(id)
	}
	sweepOrphans(p, false)
}

// signalTree signals the child's group or job, unless that name may have
// passed to a stranger.
func (p *Proc) signalTree(sig syscall.Signal) {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if treeNeedsLeader && p.reaped {
		return
	}
	p.tree.signal(p.PID(), sig)
}

// treeAlive reports whether anything remains in the child's group or job.
func (p *Proc) treeAlive() bool {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	return (!treeNeedsLeader || !p.reaped) && p.tree.alive(p.PID())
}

// descendants lists the child's live descendants; none once it is reaped,
// when its number may have a stranger's children.
func (p *Proc) descendants() []procID {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if p.reaped {
		return nil
	}
	return descendants(p.PID())
}

// stopwatch adds up the time between start and stop.
type stopwatch struct {
	mu    sync.Mutex
	since time.Time // zero while stopped
	sum   time.Duration
}

func (s *stopwatch) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.since = time.Now()
}

func (s *stopwatch) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sum += time.Since(s.since)
	s.since = time.Time{}
}

// total includes the running stretch.
func (s *stopwatch) total() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.since.IsZero() {
		return s.sum
	}
	return s.sum + time.Since(s.since)
}

// PID is the child pid, which is also its process group id.
func (p *Proc) PID() int { return p.cmd.Process.Pid }

// Lines yields stdout frames until EOF.
func (p *Proc) Lines() <-chan []byte { return p.lines }

// Done is closed after the child exited, what it wrote was read, its helpers
// were ended and it was reaped.
func (p *Proc) Done() <-chan struct{} { return p.done }

// ExitErr is the wait error once Done is closed.
func (p *Proc) ExitErr() error {
	p.exitMu.Lock()
	defer p.exitMu.Unlock()
	return p.exit
}

// WriteJSON writes v as one stdin line.
func (p *Proc) WriteJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

// CloseStdin closes the child's stdin (end of input); safe to call twice.
// Codex's app-server treats EOF as a graceful shutdown request.
func (p *Proc) CloseStdin() {
	p.inMu.Lock()
	defer p.inMu.Unlock()
	if p.inClosed {
		return
	}
	p.inClosed = true
	p.wmu.Lock()
	_ = p.stdin.Close()
	p.wmu.Unlock()
}

// Snapshot records every current descendant (any process group), so a
// later stop can kill those that left the tree or were orphaned. Without a
// subreaper (macOS) these snapshots are the only record of detached
// grandchildren.
func (p *Proc) Snapshot() {
	p.track(p.descendants())
	p.prune()
}

// prune forgets tracked processes that no longer exist (or whose pid now
// names another process), so stops stay fast in long sessions.
func (p *Proc) prune() {
	live := liveIDs()
	if live == nil {
		return
	}
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	for id := range p.tracked {
		if !live[id] {
			delete(p.tracked, id)
		}
	}
}

func (p *Proc) track(ids []procID) {
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	for _, id := range ids {
		p.tracked[id] = true
	}
}

func (p *Proc) trackedIDs() []procID {
	p.trackMu.Lock()
	defer p.trackMu.Unlock()
	out := make([]procID, 0, len(p.tracked))
	for id := range p.tracked {
		out = append(out, id)
	}
	return out
}

// SweepOrphans kills and reaps processes of this harness that were
// reparented to the daemon (Linux subreaper); a no-op elsewhere.
func (p *Proc) SweepOrphans() { sweepOrphans(p, false) }

// Stop closes stdin, waits grace for a clean exit, then SIGTERMs and
// SIGKILLs the group and any descendant that left it. Safe to call twice.
func (p *Proc) Stop(grace time.Duration) {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	p.track(p.descendants()) // before the exit path looks for helpers
	p.qOnce.Do(func() { close(p.quit) })
	p.CloseStdin()
	select {
	case <-p.done:
	case <-time.After(grace):
	}
	p.killGroup()
}

// Kill skips the stdin grace period (interrupt timeout, failed proof).
func (p *Proc) Kill() {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	p.track(p.descendants()) // before the exit path looks for helpers
	p.qOnce.Do(func() { close(p.quit) })
	p.killGroup()
}

func (p *Proc) killGroup() {
	p.track(p.descendants())
	p.prune()
	tracked := p.trackedIDs()
	if p.treeAlive() {
		p.signalTree(sigTerm)
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
		}
	}
	if p.treeAlive() {
		p.signalTree(sigKill)
	}
	for _, id := range tracked {
		killPID(id)
	}
	// Orphans reparented to the daemon (Linux subreaper) are killed and
	// reaped; tracked ones that died after the snapshot are reaped too.
	sweepOrphans(p, false)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		p.log.Printf("harness pid %d did not report exit after SIGKILL", p.PID())
	}
}

func (p *Proc) String() string { return fmt.Sprintf("pid %d", p.PID()) }
