package agentworkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/internal/lifetime"
)

// grace is how long a process's end waits at each step: for the
// process to exit after its input closes, counted from when it first
// closed, after SIGINT and after SIGTERM, before it is killed.
// workspacetest checks against the same value.
const grace = lifetime.Grace

// ladder is how Local ends a process and what it started, the one way
// for Exec, a started process's context and timeout, Process.Close and
// the workspace's Close: SIGINT, the interrupt a terminal's user sends,
// which lets a program that buffers its output write it; then SIGTERM,
// which a job a non-interactive shell put in the background does not
// ignore, as it does SIGINT, and which the MCP stdio transport's
// shutdown names; then SIGKILL. Each but the last is a grace apart.
var ladder = [...]syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL}

// group is a process Local started as the leader of a process group of
// its own, and what it started: the group's members, and the
// descendants that left it (setsid, setpgid, a shell's job control)
// that a walk of the process table finds. A descendant is found while
// its parent lives: one whose parent exited before any signal was sent
// has been given to another parent, and is not (see Reach).
type group struct {
	pgid  int
	start uint64 // the leader's start time; 0 when unknown
	// mu is held while a signal is sent and while reaped is set, so
	// signal sends nothing to the group's ID once its leader is reaped.
	// Only endLeft signals a reaped group, and only while held says its
	// ID is still its own.
	mu     sync.Mutex
	reaped bool
	// left says the leader exited by itself and was reaped while
	// something of its group still ran, and a process table could be
	// read: an Exec's leftovers, which the workspace's Close ends
	// (endLeft). The group's ID is then trusted only while a process
	// remembered as a member still holds it (held).
	left   bool
	misses int // Local's looks in a row that found nothing left running, or could not read the table
	sys    procOS
	found  map[int]uint64 // descendants found so far, in the group or out of it, by pid, with their start time
	missed map[int]int    // how many good reads of the table in a row missed each of found
	// mark, when set, says the group is one a ref names (Local.EndRef), which
	// another program started: its ID is trusted only while held says so, and a
	// descendant that left it is signalled only while its environment has the
	// mark. alone has those that did not, by pid, with their start time.
	mark  string
	alone map[int]uint64
}

// newGroup is the group of the process pid, just started.
func newGroup(pid int) *group {
	start, _ := startOf(pid)
	return &group{pgid: pid, start: start}
}

// procOS is how a group reads the process table and signals: the
// system's when a func is nil. A test gives a group a table of its own
// here, never by replacing what every group uses, since a group of an
// earlier test may still be ending.
type procOS struct {
	table  func() (map[int]procInfo, bool)
	start  func(int) (uint64, bool)
	marked func(pid int, mark string) bool
	send   func(int, syscall.Signal) error
}

func (o procOS) procs() (map[int]procInfo, bool) {
	if o.table != nil {
		return o.table()
	}
	return processes()
}

func (o procOS) startOf(pid int) (uint64, bool) {
	if o.start != nil {
		return o.start(pid)
	}
	return startOf(pid)
}

// hasMark is whether the process pid, started at start, has mark in the
// environment it was started with (refEnv). The start time is read after the
// environment, so that it is that process's environment and not a later one's.
func (o procOS) hasMark(pid int, start uint64, mark string) bool {
	marked := envMarked
	if o.marked != nil {
		marked = o.marked
	}
	if mark == "" || !marked(pid, mark) {
		return false
	}
	now, ok := o.startOf(pid)
	return ok && now == start
}

func (o procOS) kill(pid int, sig syscall.Signal) error {
	if o.send != nil {
		return o.send(pid, sig)
	}
	return syscall.Kill(pid, sig)
}

// procInfo is what a walk needs of a process.
type procInfo struct {
	ppid, pgrp int
	start      uint64 // since boot: a pid reused is another start
	zombie     bool
}

// signal sends sig to the group and to every descendant that left it,
// while the group's leader is not yet reaped, and is os.ErrProcessDone
// after.
func (g *group) signal(sig syscall.Signal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return os.ErrProcessDone
	}
	if sig == syscall.SIGKILL {
		g.kill(true)
		return nil
	}
	g.descend(sig, true)
	return g.toGroup(sig)
}

// reap records that the leader has been waited for, killing what is
// left of the group, and the descendants that left it, first when kill
// is set. Here, as the leader is reaped, the group's ID cannot yet name
// another group; later it could. So when kill is not set and something
// of the group still runs, a walk remembers it now, with its start
// time, and the group is marked left, for endLeft. Without a process
// table nothing could later tell the group's ID from one another group
// has taken, so the group is not marked, and what it left is not ended.
func (g *group) reap(kill bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if kill {
		g.kill(false)
	} else if _, ok := g.sys.procs(); ok && g.sys.kill(-g.pgid, 0) == nil {
		g.descend(0, false)
		g.left = true
	}
	g.reaped = true
}

// held reports whether the group's ID is still this group's, as ps
// shows it: the group was not left and is no ref's, or a process
// remembered as one of its members, by its start time, still holds the
// ID, or a ref's leader does. One that does not may have been given to
// another group since. Without a table (ok
// false) a left group, or a ref's, is not held: nothing can tell.
func (g *group) held(ps map[int]procInfo, ok bool) bool {
	if !g.left && g.mark == "" {
		return true
	}
	if !ok {
		return false
	}
	if p, read := ps[g.pgid]; g.mark != "" && read && p.start == g.start && p.pgrp == g.pgid {
		return true
	}
	for pid, start := range g.found {
		if p, read := ps[pid]; read && p.start == start && p.pgrp == g.pgid {
			return true
		}
	}
	return false
}

// toGroup sends sig to the group's ID while it is held.
func (g *group) toGroup(sig syscall.Signal) error {
	if g.left || g.mark != "" {
		if ps, ok := g.sys.procs(); !g.held(ps, ok) {
			return os.ErrProcessDone
		}
	}
	return g.sys.kill(-g.pgid, sig)
}

// lineage is this process and its ancestors, as ps shows them, and the
// groups they are in. No end of a process reaches any of them: they are what
// runs this program (a shell, a harness), never what it started.
func lineage(ps map[int]procInfo) (pids, groups map[int]bool) {
	pids, groups = map[int]bool{}, map[int]bool{syscall.Getpgrp(): true}
	for pid := os.Getpid(); pid > 0 && !pids[pid]; pid = ps[pid].ppid {
		pids[pid] = true
		if p, ok := ps[pid]; ok {
			groups[p.pgrp] = true
		}
	}
	return pids, groups
}

// look reports whether anything the left group's command left still
// runs, as ps, one read of the table that read reports ok, shows it: a
// process remembered, by its start time, or a member of the group while
// its ID is held. While it is held, a walk first remembers what the
// group has now, so a member started since the reap is found though the
// processes that were found then exit. Local's watch gives every group
// it keeps the same read. Without a read nothing is said to run.
func (g *group) look(ps map[int]procInfo, read bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.left || !read {
		return false
	}
	if g.held(ps, true) {
		g.descendIn(ps, 0, false)
	}
	return g.runningIn(ps, false)
}

// leftRunning is look's answer on a read of the table of its own.
func (g *group) leftRunning() bool {
	g.mu.Lock()
	left := g.left
	g.mu.Unlock()
	return left && g.look(g.sys.procs())
}

// endLeft ends what the left group's command left running, by the
// ladder, the same one every end of a process climbs, as far as Reach
// goes; it stops once nothing of it runs. Local's Close calls it.
func (g *group) endLeft() {
	for i, sig := range ladder {
		if !g.leftRunning() {
			return
		}
		g.mu.Lock()
		if sig == syscall.SIGKILL {
			g.kill(false)
		} else {
			g.descend(sig, false)
			g.toGroup(sig)
		}
		g.mu.Unlock()
		if i == len(ladder)-1 {
			return
		}
		for deadline := time.Now().Add(grace); time.Now().Before(deadline) && g.leftRunning(); {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// kill kills the group and every descendant out of it, stopping them
// first and walking again until a walk finds no more, so that none
// forks a child the kill would miss: a child whose parent is killed
// before it is found is given to another parent, and found no more.
//
// A walk reads the table before it signals, so a descendant that exits
// in between can have its ID taken by another process, which the stop
// then reaches. Once the stops are sent, each process stopped by its
// own ID or its own group's is read again, and one whose start time
// no longer matches is continued: it is not a descendant, and the
// kill's walk, which reads start times again, passes it by.
func (g *group) kill(leader bool) {
	g.toGroup(syscall.SIGSTOP)
	stopped := map[int]uint64{}
	for range 8 {
		added, sent := g.descend(syscall.SIGSTOP, leader)
		maps.Copy(stopped, sent)
		if added == 0 {
			break
		}
	}
	for target, start := range stopped {
		pid := target
		if pid < 0 {
			pid = -pid
		}
		if now, ok := g.sys.startOf(pid); ok && now != start {
			g.sys.kill(target, syscall.SIGCONT)
		}
	}
	g.descend(syscall.SIGKILL, leader)
	g.toGroup(syscall.SIGKILL)
	// A kill is sent, not done: what it reached dies when it next runs,
	// and one inside a system call (a rename, say) finishes that first,
	// so the end could return while the workspace is still being
	// changed. And a descendant a walk missed would not be reached at
	// all. So the end waits, for a bounded while, until a walk finds
	// nothing of the group's that is not yet a zombie, killing again
	// what it finds.
	for range 20 {
		if running, ok := g.running(leader); ok && !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
		g.descend(syscall.SIGKILL, leader)
		g.toGroup(syscall.SIGKILL)
	}
}

// running reports whether a walk finds anything of the group's still
// running: a member, or a descendant found, that is not yet a zombie.
// ok is false when the table could not be read.
func (g *group) running(leader bool) (running, ok bool) {
	ps, ok := g.sys.procs()
	if !ok {
		return false, false
	}
	return g.runningIn(ps, leader), true
}

// runningIn is running on ps, a read of the table.
func (g *group) runningIn(ps map[int]procInfo, leader bool) bool {
	byGroup := g.held(ps, true)
	for pid, p := range ps {
		if pid == g.pgid && !leader {
			continue
		}
		if start, ok := g.found[pid]; (byGroup && p.pgrp == g.pgid || ok && start == p.start) && !p.zombie {
			return true
		}
	}
	return false
}

// descend sends sig to every descendant of the leader that left its
// group: a process whose parent is the leader (while leader says it is
// not reaped), a member of the group, a descendant found before, or one
// of these, and so on down. It remembers every descendant it finds, the
// group's members among them, with its start time, so a later walk
// finds one that left the group after this one, though its parent has
// exited, and does not take a reused ID for it. A descendant that leads
// its own group, as one that called setsid or setpgid does, is sent sig
// by that group, so what it starts there is too; any other alone. It
// never signals this process or an ancestor, nor a group one is in: a
// descendant that joined such a group is sent sig alone. For a ref's
// group it signals no descendant without the ref's mark (see group.mark),
// and none in this process's own group. It returns how many descendants
// it found that earlier walks had not, and what it signalled: each ID,
// or a group's as its negative, with the start time the walk read for
// that process or the group's leader.
//
// A descendant that is not stopped can exit between the walk's read of
// /proc and the signal, and its ID be given to another process in that
// moment; the kill stops every descendant first, so it does not race.
func (g *group) descend(sig syscall.Signal, leader bool) (int, map[int]uint64) {
	ps, ok := g.sys.procs()
	if !ok {
		return 0, nil
	}
	return g.descendIn(ps, sig, leader)
}

// descendIn is descend on ps, a read of the table.
func (g *group) descendIn(ps map[int]procInfo, sig syscall.Signal, leader bool) (int, map[int]uint64) {
	in := map[int]bool{}
	// The leader may have been reaped by now though leader says not, as
	// Exec's is before its output is read: its ID is trusted only while
	// its start time says it is still the leader's.
	if p, ok := ps[g.pgid]; leader && ok && (g.start == 0 || p.start == g.start) {
		in[g.pgid] = true
	}
	byGroup := g.held(ps, true)
	for pid, p := range ps {
		if start, ok := g.found[pid]; byGroup && p.pgrp == g.pgid || ok && start == p.start {
			in[pid] = true
		}
	}
	for grew := true; grew; {
		grew = false
		for pid, p := range ps {
			if !in[pid] && in[p.ppid] {
				in[pid], grew = true, true
			}
		}
	}
	ours, ourGroups := lineage(ps)
	// mine is whether a process out of the group is the ref's by its mark; any
	// is of a group Local started.
	mine := func(pid int, start uint64) bool { return g.mark == "" || g.sys.hasMark(pid, start, g.mark) }
	found := make(map[int]uint64, len(g.found))
	added := 0
	signalled := map[int]uint64{}
	for pid := range in {
		p, ok := ps[pid]
		if !ok || pid == g.pgid || ours[pid] {
			continue
		}
		joined := g.mark != "" && p.pgrp == syscall.Getpgrp()
		if p.pgrp != g.pgid && !p.zombie && (joined || !mine(pid, p.start)) {
			if g.alone == nil {
				g.alone = map[int]uint64{}
			}
			g.alone[pid] = p.start
			continue
		}
		// A member of the group is remembered too: one that leaves
		// it later, and whose parent then exits, is found by this.
		if start, ok := g.found[pid]; !ok || start != p.start {
			added++
		}
		found[pid] = p.start
		if p.zombie || p.pgrp == g.pgid {
			continue // the group's own are sent sig by the group
		}
		target, start := pid, p.start
		if lead := ps[p.pgrp]; in[p.pgrp] && !ourGroups[p.pgrp] && (p.pgrp == pid || mine(p.pgrp, lead.start)) {
			target, start = -p.pgrp, lead.start
		}
		if _, ok := signalled[target]; !ok {
			signalled[target] = start
			g.sys.kill(target, sig)
		}
	}
	// One found before and not read now (its entry not readable this
	// once, or gone) is kept for one more read: forgetting it would lose
	// it for good once it has left the group and its parent has exited.
	// One that the next read misses too is taken for gone, so a leftover
	// that keeps starting children does not grow found without bound. A
	// later walk seeds one kept only while its start time matches.
	missed := map[int]int{}
	for pid, start := range g.found {
		if _, read := ps[pid]; !read && g.missed[pid] == 0 {
			found[pid] = start
			missed[pid] = 1
		}
	}
	g.found, g.missed = found, missed
	return added, signalled
}

// end climbs the ladder until exited, given how long to wait, reports
// the leader gone; the last step waits for nothing.
func (g *group) end(exited func(time.Duration) bool) {
	for i, sig := range ladder {
		g.signal(sig)
		if i == len(ladder)-1 || exited(grace) {
			return
		}
	}
}

// closedWithin reports whether ch is closed within d.
func closedWithin(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	default:
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

// Start runs a command in its own process group, with pipes for its
// standard input and output, and returns at once. Its standard error
// goes to Command.Stream, or nowhere. The process, and everything it
// started, is ended by Process.Close, by the end of ctx, by
// Command.Timeout, or by the workspace's Close, each with Local's
// ladder (SIGINT, SIGTERM, SIGKILL, a grace apart), which Close
// begins by closing the process's input and waiting for what is left of
// a grace since it was first closed; when it exits by itself, anything
// left in its group is killed.
//
// On Linux its environment has the variable AGENTWORKSPACE_PROCESS, a
// mark by which its ref (Durable) is known to be its own.
//
// With Command.Terminal, on Linux, the process runs in a session of its
// own on a pseudo-terminal; elsewhere the start is
// errors.ErrUnsupported.
func (l *Local) Start(ctx context.Context, c Command) (Process, error) {
	switch {
	case c.Stdin != nil:
		return nil, errors.New("agentworkspace: Start takes no Command.Stdin; write to Process.Stdin")
	case c.Terminal != nil && c.Stream != nil:
		return nil, fmt.Errorf("agentworkspace: a terminal merges standard error into its output; Command.Stream is refused beside it: %w", fs.ErrInvalid)
	}
	dir, env, prog, err := l.prepare(c)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cancel := context.CancelFunc(func() {})
	if c.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
	}
	if c.Terminal != nil {
		return l.startTerminal(ctx, cancel, c, dir, env, prog)
	}
	// os.Pipe rather than exec's StdinPipe and StdoutPipe: exec closes
	// those when the process exits, which would cut a reader short of
	// output still in the pipe, and here something waits from the
	// start. The child holds the other ends directly.
	inR, inW, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		cancel()
		return nil, err
	}
	// Standard error is a pipe this copies to Stream, so that exec
	// starts no copying of its own and the wait returns as the process
	// exits, while its group can still be told apart from a later one.
	var errR, errW *os.File
	if c.Stream != nil {
		if errR, errW, err = os.Pipe(); err != nil {
			inR.Close()
			inW.Close()
			outR.Close()
			outW.Close()
			cancel()
			return nil, err
		}
	}
	cmd := exec.Command(prog, c.Args[1:]...)
	cmd.Args[0] = c.Args[0]
	mark := newMark()
	cmd.Dir, cmd.Env = dir, refEnv(env, mark)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin, cmd.Stdout = inR, outW
	if errW != nil {
		cmd.Stderr = errW
	}

	l.mu.Lock()
	if l.closed {
		err = fs.ErrClosed
	} else {
		err = cmd.Start()
	}
	inR.Close()
	outW.Close()
	if errW != nil {
		errW.Close()
	}
	if err != nil {
		l.mu.Unlock()
		inW.Close()
		outR.Close()
		if errR != nil {
			errR.Close()
		}
		cancel()
		return nil, err
	}
	p := &localProcess{
		owner:   l,
		cmd:     cmd,
		group:   newGroup(cmd.Process.Pid),
		mark:    mark,
		stdin:   &lifetime.Input{WriteCloser: inW},
		stdout:  outR,
		reaped:  make(chan struct{}),
		done:    make(chan struct{}),
		closing: make(chan struct{}),
		ended:   make(chan struct{}),
	}
	l.procs[p] = struct{}{}
	l.mu.Unlock()
	var copied chan struct{}
	if errR != nil {
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			if _, err := io.Copy(c.Stream, errR); err != nil {
				// Keep draining, or the process blocks on a full pipe.
				io.Copy(io.Discard, errR)
			}
		}()
	}
	go p.wait(errR, copied)
	go p.watch(ctx, cancel)
	return p, nil
}

// localProcess is a process Local started.
type localProcess struct {
	owner  *Local
	cmd    *exec.Cmd
	group  *group
	mark   string          // what its environment is marked with (newMark), or ""
	stdin  *lifetime.Input // the write end, or the terminal's input
	stdout io.ReadCloser   // the read end, or the terminal's output
	term   *os.File        // the terminal's master, nil without one

	mu     sync.Mutex
	exited bool  // the process has been reaped
	ending error // the context's error, once the context began ending it before the process exited
	status int
	err    error

	reaped    chan struct{} // closed once the process has exited and been reaped
	done      chan struct{} // closed once the process has exited and status and err are set
	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	ended     chan struct{} // closed once watch has ended the process group
}

func (p *localProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *localProcess) Stdout() io.ReadCloser { return p.stdout }

func (p *localProcess) Wait() (int, error) {
	<-p.done
	return p.status, p.err
}

func (p *localProcess) Signal(sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("agentworkspace: cannot send %v: %w", sig, errors.ErrUnsupported)
	}
	return p.group.signal(s)
}

func (p *localProcess) Close() error {
	p.closeOnce.Do(func() { close(p.closing) })
	<-p.ended
	p.stdin.Close()
	p.stdout.Close()
	p.owner.mu.Lock()
	delete(p.owner.procs, p)
	p.owner.mu.Unlock()
	return nil
}

// wait reaps the process, kills what it left running, and records how
// it ended. errR, when not nil, is the standard error pipe being copied
// until copied is closed.
func (p *localProcess) wait(errR *os.File, copied chan struct{}) {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.exited = true
	p.mu.Unlock()
	close(p.reaped)
	// Anything the process started goes with it.
	p.group.reap(true)
	if errR != nil {
		// What the group wrote is read to the end, unless something
		// outside the group holds the pipe open.
		t := time.NewTimer(waitDelay)
		select {
		case <-copied:
		case <-t.C:
			errR.Close()
			<-copied
		}
		t.Stop()
		errR.Close()
	}
	status := -1
	if p.cmd.ProcessState != nil {
		status = p.cmd.ProcessState.ExitCode()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// A status is not a failure to wait.
		err = nil
	}
	p.mu.Lock()
	if p.ending != nil {
		err = p.ending
	}
	p.status, p.err = status, err
	p.mu.Unlock()
	close(p.done)
}

// watch ends the process when the context ends or Close is called,
// whichever is first.
func (p *localProcess) watch(ctx context.Context, cancel context.CancelFunc) {
	defer close(p.ended)
	defer cancel()
	select {
	case <-ctx.Done():
		p.mu.Lock()
		if !p.exited {
			p.ending = ctx.Err()
		}
		p.mu.Unlock()
		p.end(false)
	case <-p.closing:
		p.end(true)
	}
}

// end ends the process group, unless the process has exited, when
// wait already has: politely, by closing the process's input and
// waiting a grace from when it was first closed, when Close asked;
// then with the ladder.
func (p *localProcess) end(polite bool) {
	if polite {
		p.stdin.Close()
		if p.exitsWithin(p.stdin.Left(grace)) {
			return
		}
	}
	p.group.end(p.exitsWithin)
	<-p.done
}

// exitsWithin reports whether the process exits within d.
func (p *localProcess) exitsWithin(d time.Duration) bool { return closedWithin(p.reaped, d) }
