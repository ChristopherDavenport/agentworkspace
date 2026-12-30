package container

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/internal/lifetime"
)

// grace is how long a process's end waits at each step of the ladder, Local's
// value: for the process to exit after its input closes, after SIGINT, and after
// SIGTERM, before it is killed. A variable for the tests.
var grace = lifetime.Grace

// probeWait bounds each docker inspect and docker cp a launch makes: more than
// removeWait, as docker inspect waits for a container that a slow runtime (gVisor,
// Kata) is still starting, and the wait for it to run is startWait's. A variable
// for the tests.
var probeWait = startWait

// ladder is how a process and what it started are ended, Local's: SIGINT, then
// SIGTERM, then SIGKILL.
var ladder = [...]syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL}

// endKind is what ended a process.
type endKind int

const (
	endNone    endKind = iota // nothing did: the program ended by itself
	endTimeout                // Command.Timeout, counted from when the process ran
	endCtx                    // the caller's context
	endClosed                 // Close, of the process or of the starter
)

// errTimeout is the cause of the context that Command.Timeout ends.
var errTimeout = errors.New("container: the command's timeout passed")

// begin records what began ending the process, unless the program has ended by
// itself or something else began it: the first cause wins.
func (p *containerProcess) begin(kind endKind, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.endKind == endNone && !p.exited() {
		p.endKind, p.ending = kind, err
	}
}

// endedBy is what began ending the process, with its error (the context's for
// endCtx), once it is over.
func (p *containerProcess) endedBy() (endKind, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.endKind, p.ending
}

// containerProcess is a process of a Starter, in a container of its own that
// lives exactly as long. Start returns it as an agentworkspace.Process, and Exec
// runs one to its end.
//
// Four things share it. The goroutine of docker start (runStart) sets
// startExit and startErr and then closes started. finish waits for started,
// reads the container's state, removes the container, its sidecar and its lock
// file, and then closes done after setting status and err. watch ends the
// process when its context ends or Close is called. Its callers use the
// channels; mu guards what two goroutines write.
type containerProcess struct {
	s      *Starter
	id     string // the container's
	name   string
	lock   *os.File        // the name's lock, held until the container is removed
	eg     *egress         // an allow network's sidecar, or nil
	stdin  *lifetime.Input // nil for an Exec
	stdout io.ReadCloser
	prog   string  // the command's program, as it was given
	pumps  []*pump // the copies into a Stream

	startCtx    context.Context // docker start's own context: only this starter ends the client
	startCancel context.CancelFunc

	// mu guards sent, endKind, ending and removed.
	mu sync.Mutex
	// sent counts, for each signal number, the kills of this starter that were
	// delivered or are being tried, so an exit code of 128 plus one of them is
	// known to be a signal's end, and not the program's own exit. A number with
	// none has no entry.
	sent map[int]int
	// endKind says what began ending the process before docker start returned,
	// the first cause only: endNone while nothing has. ending is the error Wait
	// then gives: the context's error for the context or the timeout, nil for a
	// Close.
	endKind endKind
	ending  error
	// killing is held for reading by every kill for as long as it takes, and for
	// writing by finish while it reads sent, so the exit it reads is judged
	// against the signals that were delivered, not ones still being tried.
	// Taken before mu.
	killing sync.RWMutex
	// removed is set once the starter itself removed the container (the
	// ladder's last resort, or an abort), so a container found gone was not
	// removed by anything else.
	removed bool

	started   chan struct{} // closed once docker start has returned
	copied    chan struct{} // closed once the output of a Stream has been written, or given up on
	cutShort  bool          // a Stream was not given all its output, set before copied closes
	read      chan struct{} // closed once finish has read the final state, before it removes the container
	state     containerState
	stateErr  error // state and stateErr are set before read closes
	startExit int   // docker start's exit code, set before started closes
	startErr  error // docker start's error, set before started closes

	rmOnce sync.Once
	rmErr  error // the container's removal, set by remove

	done   chan struct{} // closed once the container is removed and status and err are set
	status int
	err    error
	endErr error // the sidecar's and the lock file's end, set before done closes

	closing   chan struct{} // closed by Close
	closeOnce sync.Once
	ended     chan struct{} // closed once watch has finished
}

var _ workspace.Process = (*containerProcess)(nil)

func newProcess(s *Starter, id, name string, lock *os.File, eg *egress, st streams) *containerProcess {
	ctx, cancel := context.WithCancel(context.Background())
	p := &containerProcess{
		s: s, id: id, name: name, lock: lock, eg: eg, pumps: st.pumps,
		startCtx: ctx, startCancel: cancel,
		sent:    map[int]int{},
		started: make(chan struct{}), copied: make(chan struct{}), read: make(chan struct{}), done: make(chan struct{}),
		closing: make(chan struct{}), ended: make(chan struct{}),
	}
	// Exec has no pipes.
	if st.inW != nil {
		p.stdin = &lifetime.Input{WriteCloser: st.inW}
	}
	if st.outR != nil {
		p.stdout = st.outR
	}
	return p
}

func (p *containerProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *containerProcess) Stdout() io.ReadCloser { return p.stdout }

// Wait waits until the container is removed and returns the program's exit
// status: -1 when a signal this starter sent ended it, and the context's error
// when the context or the timeout did. A Stream that was not given all of the
// output is no error of Wait's; Exec reports it (cutShortErr).
func (p *containerProcess) Wait() (int, error) {
	<-p.done
	return p.status, p.err
}

// cutShortErr is the error Exec returns beside its result when the program ended
// by itself, Wait has no error, and a Stream was not given all of the output;
// nil otherwise. It is for a process that is over: Wait has returned.
func (p *containerProcess) cutShortErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.endKind == endNone && p.err == nil && p.cutShort {
		return cutOutput{p.prog}
	}
	return nil
}

// exited reports whether docker start has returned.
func (p *containerProcess) exited() bool {
	select {
	case <-p.started:
		return true
	default:
		return false
	}
}

// exitsWithin reports whether docker start returns within d.
func (p *containerProcess) exitsWithin(d time.Duration) bool {
	select {
	case <-p.started:
		return true
	default:
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.started:
		return true
	case <-t.C:
		return false
	}
}

// runStart is docker start, attached, on a context of its own: the caller's
// context ends the process by the ladder, never by killing the docker client.
// When it returns it closes the ends the starter kept of the pipes the client
// held.
func (p *containerProcess) runStart(args []string, st streams) {
	defer p.startCancel()
	p.startExit, p.startErr = p.s.docker.Run(p.startCtx, args, st.stdin, st.stdout, st.stderr)
	for _, c := range st.after {
		c.Close()
	}
	// Nothing more is written to the pipes of a Stream, so its copy sees the end
	// of the output.
	for _, pm := range st.pumps {
		pm.closeWrite()
	}
	close(p.started)
	// The end of the process waits for what the Stream was given a copyWait at
	// most: a Stream whose Write blocks is abandoned, and holds nothing up.
	for _, pm := range st.pumps {
		if pm.finish() {
			p.cutShort = true
		}
	}
	close(p.copied)
}

// endStreams starts the time each Stream has left: the process's end has begun.
func (p *containerProcess) endStreams() {
	for _, pm := range p.pumps {
		pm.end()
	}
}

// containerState is the part of docker inspect's State a process reads.
type containerState struct {
	Running   bool
	ExitCode  int
	Error     string
	StartedAt string
}

// ran reports whether the container ever started: docker's zero time is
// 0001-01-01.
func (s containerState) ran() bool {
	return s.StartedAt != "" && !strings.HasPrefix(s.StartedAt, "0001-01-01")
}

func readState(ctx context.Context, d Docker, id string) (containerState, error) {
	out, err := dockerOutput(ctx, d, []string{"inspect", "-f", "{{json .State}}", id}, nil)
	if err != nil {
		return containerState{}, err
	}
	var st containerState
	if err := json.Unmarshal(bytes.TrimSpace(out), &st); err != nil {
		return containerState{}, fmt.Errorf("container: the state of %s: %w", id, err)
	}
	return st, nil
}

// awaitRunning polls the container's state until it runs, or until docker start
// has returned: a container that ran and ended meanwhile is a process that
// already exited; one with no start time did not run, and the error says what
// docker held against it. It gives up when ctx ends, the starter closes, or
// startWait passes.
func (p *containerProcess) awaitRunning(ctx context.Context) error {
	deadline := time.Now().Add(startWait)
	for {
		if p.s.isClosed() {
			return fs.ErrClosed
		}
		// Once docker start has returned, finish has read the container's state
		// and then removes the container, so that state is the final one, and
		// the container may be gone: a program that ends at once is a process
		// that already exited, not a failed start.
		var st containerState
		var err error
		final := p.exited()
		if !final {
			// An inspect that does not answer is bounded, as the whole wait is
			// not enough: a hung docker must not hold the launch up.
			rctx, cancel := context.WithTimeout(ctx, probeWait)
			st, err = readState(rctx, p.s.docker, p.id)
			if err != nil && ctx.Err() == nil && rctx.Err() != nil {
				err = fmt.Errorf("docker inspect did not answer within %s", probeWait)
			}
			cancel()
			if err != nil && p.exited() {
				final = true
			}
		}
		if final {
			<-p.read
			st, err = p.state, p.stateErr
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			return fmt.Errorf("container: %q: %w", p.name, err)
		case st.Running:
			return nil
		case final:
			if st.ran() {
				return nil
			}
			if st.Error != "" {
				return fmt.Errorf("container: the program did not start: %s", st.Error)
			}
			return fmt.Errorf("container: the program did not start: docker start exited with code %d%s", p.startExit, errSuffix(p.startErr))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container: %q did not run within %s", p.name, startWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.started:
		case <-time.After(pollEvery):
		}
	}
}

func errSuffix(err error) string {
	if err == nil {
		return ""
	}
	return ": " + err.Error()
}

// abort ends a process that was never returned to the caller: its container is
// removed, and finish then ends the sidecar and the lock file. Nothing will read
// its output, so first each Stream's copy is cut at once, what it reads
// discarded, and the starter's end of standard output closed: docker's client is
// then not blocked writing either while docker rm -f runs. The error is cause
// with what could not be removed.
func (p *containerProcess) abort(cause error) error {
	for _, pm := range p.pumps {
		pm.stop()
	}
	if p.stdout != nil {
		p.stdout.Close()
	}
	p.remove()
	<-p.done
	return joinErr(cause, p.rmErr, p.endErr)
}

// remove removes the container with docker rm -f -v on a context of its own,
// once, and ends the docker client with it. A container already gone is
// removed.
func (p *containerProcess) remove() error {
	p.rmOnce.Do(func() {
		p.mu.Lock()
		p.removed = true
		p.mu.Unlock()
		if err := removeNamed(p.s.docker, p.id); err != nil {
			p.rmErr = fmt.Errorf("container: removing %q: %w", p.name, err)
		}
		p.startCancel()
	})
	return p.rmErr
}

// finish is the end of the process: once docker start has returned it reads the
// container's state, removes the container, then the sidecar, then the lock
// file (which stays, free, for Sweep when the container or the sidecar could
// not be removed), and sets what Wait returns.
func (p *containerProcess) finish() {
	<-p.started
	<-p.copied
	rctx, cancel := context.WithTimeout(context.Background(), removeWait)
	st, serr := readState(rctx, p.s.docker, p.id)
	cancel()
	p.state, p.stateErr = st, serr
	close(p.read)
	status, err := -1, error(nil)
	switch {
	case serr != nil && noSuchContainer(serr):
		// Gone. When the starter ended the process (its context, its timeout,
		// a Close) or removed the container itself (the ladder's last resort, an
		// abort), that is the end it made, and what Wait gives is its cause's.
		// When nothing of the starter's did, something outside removed it, and
		// the program's status is unknown.
		p.mu.Lock()
		byUs := p.endKind != endNone || p.removed
		p.mu.Unlock()
		if !byUs {
			err = fmt.Errorf("container: %q was removed by something outside the starter, so its exit status is unknown: %w", p.name, serr)
		}
	case serr != nil:
		err = fmt.Errorf("container: the exit status of %q is unknown: %w", p.name, serr)
	case st.Running:
		err = fmt.Errorf("container: docker start ended while %q still ran%s; the container was removed", p.name, errSuffix(p.startErr))
	default:
		status = st.ExitCode
		// Docker's init gives a signal's death as 128 plus its number, and a
		// program may exit with such a number by itself: only a signal this
		// starter sent counts. A runtime may also end a process it was sent a
		// signal with SIGKILL in its place (kata does, for SIGTERM), so a 137
		// after any signal was sent is a signal's end as well.
		p.killing.Lock()
		p.mu.Lock()
		if status > 128 && (p.sent[status-128] > 0 || (status-128 == int(syscall.SIGKILL) && len(p.sent) > 0)) {
			status = -1
		}
		p.mu.Unlock()
		p.killing.Unlock()
	}
	rerr := p.remove()
	serr = p.eg.stop()
	p.endErr = errors.Join(serr, endRun(p.s.lockDir, p.name, p.lock, rerr == nil && serr == nil))
	p.mu.Lock()
	if p.ending != nil && err == nil {
		err = p.ending
	}
	p.mu.Unlock()
	p.status, p.err = status, err
	close(p.done)
}

// Signal sends sig to the process and, through docker's init, to its group, with
// docker kill. A signal that is not a syscall.Signal is errors.ErrUnsupported;
// os.ErrProcessDone once the process has exited.
func (p *containerProcess) Signal(sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok || s <= 0 || s > 64 {
		return fmt.Errorf("container: cannot send %v: %w", sig, errors.ErrUnsupported)
	}
	if p.exited() {
		return os.ErrProcessDone
	}
	return p.kill(s)
}

// kill is docker kill -s of the signal's number. The signal is recorded first,
// so an exit it causes is known to be its, and this kill's record is taken back
// when docker says the container is not running or is gone: it delivered
// nothing, so it does not make an exit of 128 plus its number a signal's, though
// an earlier kill of the same signal still does. killing is held for the
// whole of it, so finish does not read the record between the two.
func (p *containerProcess) kill(sig syscall.Signal) error {
	p.killing.RLock()
	defer p.killing.RUnlock()
	p.mu.Lock()
	p.sent[int(sig)]++
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), removeWait)
	defer cancel()
	_, err := dockerOutput(ctx, p.s.docker, []string{"kill", "-s", strconv.Itoa(int(sig)), p.id}, nil)
	if err != nil && (noSuchContainer(err) || strings.Contains(err.Error(), "is not running")) {
		p.mu.Lock()
		if p.sent[int(sig)]--; p.sent[int(sig)] == 0 {
			delete(p.sent, int(sig))
		}
		p.mu.Unlock()
		return os.ErrProcessDone
	}
	return err
}

// Close ends the process, if it still runs, and everything it started: it
// closes the input and gives the process a grace to exit, counted from when the
// input was first closed, then climbs the ladder
// (SIGINT, SIGTERM, SIGKILL, a grace apart), and docker rm -f -v ends it if
// docker kill did not. It returns once the container is removed, with the error
// of a removal that failed, the lock file then kept for Sweep. It may be called
// more than once.
func (p *containerProcess) Close() error {
	p.closeOnce.Do(func() { close(p.closing) })
	<-p.ended
	<-p.done
	if p.stdin != nil {
		p.stdin.Close()
	}
	if p.stdout != nil {
		p.stdout.Close()
	}
	p.s.forget(p)
	return errors.Join(p.rmErr, p.endErr)
}

// watch ends the process when ctx ends or Close is called, whichever is first,
// and does nothing once the process has ended by itself.
func (p *containerProcess) watch(ctx context.Context, cancel context.CancelFunc) {
	defer close(p.ended)
	defer cancel()
	select {
	case <-ctx.Done():
		if errors.Is(context.Cause(ctx), errTimeout) {
			p.begin(endTimeout, context.DeadlineExceeded)
		} else {
			p.begin(endCtx, ctx.Err())
		}
		p.endStreams()
		p.climb(false)
	case <-p.closing:
		p.begin(endClosed, nil)
		p.endStreams()
		p.climb(true)
	case <-p.done:
	}
}

// climb ends the process: politely first, by closing its input and waiting a
// grace from when it was first closed, when Close asked; then the ladder; and a removal when the container
// outlives its SIGKILL. When Close asked and docker kill says the program has
// already ended, the client is held by output nobody reads, and the output is
// closed.
func (p *containerProcess) climb(polite bool) {
	if polite {
		wait := grace
		if p.stdin != nil {
			p.stdin.Close()
			wait = p.stdin.Left(grace)
		}
		if p.exitsWithin(wait) {
			<-p.done
			return
		}
	}
	for i, sig := range ladder {
		if err := p.kill(sig); polite && errors.Is(err, os.ErrProcessDone) && p.stdout != nil {
			// The program has ended and docker's client has not returned: it is
			// blocked writing output nobody reads into a full pipe. Close means the
			// caller is done with the output, so closing it fails the client's
			// write and docker start returns. Not done when the context or the
			// timeout ended the process, since a reader may still be draining.
			p.stdout.Close()
		}
		if i == len(ladder)-1 {
			break
		}
		if p.exitsWithin(grace) {
			<-p.done
			return
		}
	}
	if !p.exitsWithin(grace) {
		// docker kill did not end it: removing the container does.
		p.remove()
	}
	<-p.done
}

// notFound is a program the lookup did not find: fs.ErrNotExist, as every
// backend's is, and exec.ErrNotFound as Local's is.
type notFound struct{ msg string }

func (e *notFound) Error() string { return e.msg }
func (e *notFound) Is(target error) bool {
	return target == fs.ErrNotExist || target == exec.ErrNotFound
}

// findProgram looks prog up in the created container id, as execvp(3) would
// on the PATH of env, before anything runs: a name with a slash is that path,
// relative to dir; a bare name is looked for in each absolute entry of PATH, in
// order, and an empty or relative entry is skipped. It returns the absolute path
// found and whether the container must be made again with it as its entrypoint:
// a bare name, when PATH holds an empty or relative entry, which the
// container's own lookup would take another file from.
func (s *Starter) findProgram(ctx context.Context, id, prog, dir string, env []string) (abs string, pin bool, err error) {
	if strings.Contains(prog, "/") {
		p := prog
		if !path.IsAbs(p) {
			p = path.Join(dir, p)
		}
		ok, why, err := s.programAt(ctx, id, p)
		switch {
		case err != nil:
			return "", false, err
		case why != nil:
			return "", false, fmt.Errorf("container: %s: %w", prog, why)
		case !ok:
			return "", false, &notFound{"container: " + prog + ": no such file in the container"}
		}
		return p, false, nil
	}
	var list string
	havePath := false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			list, havePath = v, true
		}
	}
	var cands []string
	relative := false
	for _, d := range filepath.SplitList(list) {
		if !path.IsAbs(d) {
			relative = true
			continue
		}
		cands = append(cands, path.Join(d, prog))
	}
	type found struct {
		ok  bool
		err error
	}
	results := make([]found, len(cands))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, c := range cands {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			ok, _, err := s.programAt(ctx, id, c)
			results[i] = found{ok, err}
		})
	}
	wg.Wait()
	for i, r := range results {
		switch {
		case r.err != nil:
			return "", false, r.err
		case r.ok:
			return cands[i], relative, nil
		}
	}
	if !havePath {
		return "", false, &notFound{"container: " + prog + ": executable file not found: Env sets no PATH, and a bare name is looked up on the PATH of Env alone (ImageEnv reads the image's, to put in Env)"}
	}
	return "", false, &notFound{"container: " + prog + ": executable file not found in the PATH of Env"}
}

// programAt reports whether p in the created container id is a regular file with
// an execute bit, as docker cp -L (which follows links) says, by reading the
// first header of the tar it writes and then ending it. why is set when p is
// there but is no program; err when docker could not tell. "Could not find the
// file", "no such file" and "not a directory" mean p is not there.
func (s *Starter) programAt(ctx context.Context, id, p string) (ok bool, why, err error) {
	// The command is bounded: a docker that does not answer must not hold the
	// launch up. It is ended by cancel as well once the header is read.
	cctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	pr, pw := io.Pipe()
	var se capture
	type result struct {
		exit int
		err  error
	}
	res := make(chan result, 1)
	go func() {
		exit, err := s.docker.Run(cctx, []string{"cp", "-L", id + ":" + p, "-"}, nil, pw, &se)
		pw.Close()
		res <- result{exit, err}
	}()
	hdr, rerr := tar.NewReader(pr).Next()
	// What follows the header is not read: the copy is ended, and its failure
	// from here on is expected.
	pr.Close()
	cancel()
	r := <-res
	if rerr == nil {
		switch {
		case hdr.Typeflag != tar.TypeReg:
			return false, fmt.Errorf("not a regular file: %w", fs.ErrInvalid), nil
		case hdr.Mode&0o111 == 0:
			return false, fmt.Errorf("not executable: %w", fs.ErrPermission), nil
		}
		return true, nil, nil
	}
	if e := ctx.Err(); e != nil {
		return false, nil, e
	}
	if r.err != nil {
		if errors.Is(r.err, context.DeadlineExceeded) {
			return false, nil, fmt.Errorf("container: looking up %s: docker cp did not answer within %s", p, probeWait)
		}
		return false, nil, fmt.Errorf("container: looking up %s: %w", p, r.err)
	}
	msg := strings.ToLower(se.text())
	for _, missing := range []string{"could not find the file", "no such file", "not a directory"} {
		if strings.Contains(msg, missing) {
			return false, nil, nil
		}
	}
	return false, nil, fmt.Errorf("container: looking up %s: %w", p, &dockerFailure{sub: "cp", exit: r.exit, msg: lastLines(se.text(), 5)})
}
