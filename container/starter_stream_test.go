package container

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// blockingStream is a Stream whose Write does not return until it is released:
// a reader that has stopped, or a pipe that nobody drains.
type blockingStream struct {
	entered chan struct{} // closed when the first Write is held
	release chan struct{}
	once    sync.Once
	rel     sync.Once
}

// newBlockingStream makes one, released when the test ends so its goroutines do.
func newBlockingStream(t *testing.T) *blockingStream {
	t.Helper()
	b := &blockingStream{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(b.free)
	return b
}

func (b *blockingStream) free() { b.rel.Do(func() { close(b.release) }) }

func (b *blockingStream) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return len(p), nil
}

// held waits for a Write to be held.
func (b *blockingStream) held(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream was never written")
	}
}

// shortCopyWait shortens the wait for a Stream's output for a test.
func shortCopyWait(t *testing.T) {
	t.Helper()
	old := copyWait
	copyWait = 300 * time.Millisecond
	t.Cleanup(func() { copyWait = old })
}

// TestStarterABlockedStreamHoldsNothingUp: a Stream whose Write blocks does not
// hold up Process.Close, Wait, Exec (ended by its context, by its Timeout, or by
// itself) or the starter's Close: each returns in a bounded time.
func TestStarterABlockedStreamHoldsNothingUp(t *testing.T) {
	const bound = 15 * time.Second
	t.Run("Start then Close", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", "echo x >&2; cat"}, Stream: bs})
		if err != nil {
			t.Fatal(err)
		}
		bs.held(t)
		var cerr error
		boundedly(t, bound, "Close", func() { cerr = p.Close() })
		if cerr != nil {
			t.Errorf("Close = %v", cerr)
		}
		noTrace(t, h, lockDir)
	})
	t.Run("Wait after the program ended", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", "echo x >&2"}, Stream: bs})
		if err != nil {
			t.Fatal(err)
		}
		bs.held(t)
		var status int
		var werr error
		boundedly(t, bound, "Wait", func() { status, werr = p.Wait() })
		if status != 0 || werr != nil {
			t.Errorf("Wait = %d, %v; want 0 and no error", status, werr)
		}
		boundedly(t, bound, "Close", func() { p.Close() })
		noTrace(t, h, lockDir)
	})
	t.Run("Exec that ends by itself", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		var out *workspace.Output
		var err error
		boundedly(t, bound, "Exec", func() {
			out, err = s.Exec(context.Background(), workspace.Command{Args: []string{"sh", "-c", "echo x; echo y >&2"}, Stream: bs})
		})
		if !errors.Is(err, workspace.ErrCutShort) || !errors.Is(err, exec.ErrWaitDelay) || out == nil || out.ExitCode != 0 {
			t.Errorf("Exec = %+v, %v; want status 0 and ErrCutShort", out, err)
		}
		noTrace(t, h, lockDir)
	})
	t.Run("Exec ended by its context", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		var out *workspace.Output
		var err error
		boundedly(t, bound, "Exec", func() {
			out, err = s.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", "echo x >&2; sleep 30"}, Stream: bs})
		})
		if out == nil || !out.Interrupted || out.ExitCode != -1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Exec = %+v, %v; want Interrupted and the context's error", out, err)
		}
		noTrace(t, h, lockDir)
	})
	t.Run("Exec ended by its Timeout", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		var out *workspace.Output
		var err error
		boundedly(t, bound, "Exec", func() {
			out, err = s.Exec(context.Background(), workspace.Command{Args: []string{"sh", "-c", "echo x >&2; sleep 30"}, Stream: bs, Timeout: 500 * time.Millisecond})
		})
		if err != nil || out == nil || !out.TimedOut || out.ExitCode != -1 {
			t.Errorf("Exec = %+v, %v; want TimedOut and no error", out, err)
		}
		noTrace(t, h, lockDir)
	})
	t.Run("the starter's Close", func(t *testing.T) {
		shortCopyWait(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		if _, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", "echo x >&2; sleep 30"}, Stream: bs}); err != nil {
			t.Fatal(err)
		}
		bs.held(t)
		var cerr error
		boundedly(t, bound, "the starter's Close", func() { cerr = s.Close() })
		if cerr != nil {
			t.Errorf("Close = %v", cerr)
		}
		noTrace(t, h, lockDir)
	})
}

// slowStream takes its time over each Write, and keeps all it is given.
type slowStream struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *slowStream) Write(p []byte) (int, error) {
	time.Sleep(100 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *slowStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// TestStarterASlowStreamLosesNothing: a Stream that is slow within the wait for
// the output has everything it was given by the time the process is over.
func TestStarterASlowStreamLosesNothing(t *testing.T) {
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
	ss := &slowStream{}
	out, err := s.Exec(context.Background(), workspace.Command{
		Args:   []string{"sh", "-c", "for i in 1 2 3 4 5; do echo line$i; echo err$i >&2; sleep 0.05; done"},
		Stream: ss,
	})
	if err != nil || out.ExitCode != 0 {
		t.Fatalf("Exec = %+v, %v", out, err)
	}
	got := ss.text()
	for _, want := range []string{"line1\n", "line5\n", "err1\n", "err5\n"} {
		if !bytes.Contains([]byte(got), []byte(want)) {
			t.Errorf("the stream got %q, lacks %q", got, want)
		}
	}
	if len(got) != len("line1\nerr1\n")*5 {
		t.Errorf("the stream got %d bytes, want %d: %q", len(got), len("line1\nerr1\n")*5, got)
	}
	noTrace(t, h, lockDir)
}

// slowFirst takes d over its first Write, and keeps what it is given.
type slowFirst struct {
	d     time.Duration
	first sync.Once
	keeping
}

func (s *slowFirst) Write(p []byte) (int, error) {
	s.first.Do(func() { time.Sleep(s.d) })
	return s.keeping.Write(p)
}

// keeping is a Stream that keeps what it is given.
type keeping struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (k *keeping) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.buf.Write(p)
}

func (k *keeping) text() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.buf.String()
}

// TestStarterOutputASlowStreamMissedIsCutShort: a Write that takes longer than
// the wait for the output leaves what came after it unwritten, which Exec says
// with ErrCutShort beside the command's status, and Wait does not report.
func TestStarterOutputASlowStreamMissedIsCutShort(t *testing.T) {
	const script = "echo one >&2; sleep 0.2; echo two >&2; exit 3"
	for _, how := range []string{"Exec", "Start"} {
		t.Run(how, func(t *testing.T) {
			shortCopyWait(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
			ss := &slowFirst{d: 2 * time.Second}
			cmd := workspace.Command{Args: []string{"sh", "-c", script}, Stream: ss}
			var status int
			var err error
			if how == "Exec" {
				var out *workspace.Output
				boundedly(t, 15*time.Second, "Exec", func() { out, err = s.Exec(context.Background(), cmd) })
				if out == nil {
					t.Fatalf("Exec = nil, %v", err)
				}
				status = out.ExitCode
			} else {
				p, serr := s.Start(context.Background(), cmd)
				if serr != nil {
					t.Fatal(serr)
				}
				boundedly(t, 15*time.Second, "Wait", func() { status, err = p.Wait() })
				p.Close()
			}
			if how == "Exec" {
				if status != 3 || !errors.Is(err, workspace.ErrCutShort) || !errors.Is(err, exec.ErrWaitDelay) {
					t.Errorf("Exec = %d, %v; want 3 and ErrCutShort", status, err)
				}
			} else if status != 3 || err != nil {
				t.Errorf("Wait = %d, %v; want 3 and no error", status, err)
			}
			if got := ss.text(); strings.Contains(got, "two") {
				t.Errorf("the stream got %q: the second line was to be cut", got)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// failingStream fails every Write.
type failingStream struct{}

func (failingStream) Write([]byte) (int, error) { return 0, errors.New("no more") }

// TestStarterAFailedStreamIsNotCutShort: a Stream whose Write fails is not
// written again, and what it then misses is no error of the Exec's.
func TestStarterAFailedStreamIsNotCutShort(t *testing.T) {
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
	out, err := s.Exec(context.Background(), workspace.Command{
		Args:   []string{"sh", "-c", "echo one >&2; sleep 0.2; echo two >&2"},
		Stream: failingStream{},
	})
	if err != nil || out.ExitCode != 0 {
		t.Errorf("Exec = %+v, %v", out, err)
	}
	noTrace(t, h, lockDir)
}

// TestStarterABlockedStreamUnderOutputHoldsNoEndUp: a Stream whose Write never
// returns, under output that does not stop, holds up neither Close nor a
// Timeout: the output is discarded once the Stream is out of time, so docker's
// client is not blocked on a full pipe, and the container is removed.
func TestStarterABlockedStreamUnderOutputHoldsNoEndUp(t *testing.T) {
	// The fake's removal of a container whose client is blocked takes five
	// seconds, more than either bound.
	const flood = "trap '' INT TERM; while :; do head -c 100000 /dev/zero >&2; sleep 0.05; done"
	t.Run("Close", func(t *testing.T) {
		shortCopyWait(t)
		shortGrace(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", flood}, Stream: bs})
		if err != nil {
			t.Fatal(err)
		}
		bs.held(t)
		time.Sleep(300 * time.Millisecond) // the pipe fills
		var cerr error
		boundedly(t, 3*time.Second, "Close", func() { cerr = p.Close() })
		if cerr != nil {
			t.Errorf("Close = %v", cerr)
		}
		if status, err := p.Wait(); status != -1 || err != nil {
			t.Errorf("Wait = %d, %v; want -1 and no error", status, err)
		}
		noTrace(t, h, lockDir)
	})
	t.Run("Timeout", func(t *testing.T) {
		shortCopyWait(t)
		shortGrace(t)
		h := newHostDocker(t)
		s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
		bs := newBlockingStream(t)
		var out *workspace.Output
		var err error
		boundedly(t, 4*time.Second, "Exec", func() {
			out, err = s.Exec(context.Background(), workspace.Command{Args: []string{"sh", "-c", flood}, Stream: bs, Timeout: 500 * time.Millisecond})
		})
		if err != nil || out == nil || !out.TimedOut || out.ExitCode != -1 {
			t.Errorf("Exec = %+v, %v; want TimedOut and no error", out, err)
		}
		noTrace(t, h, lockDir)
	})
}

// TestStarterCloseDuringAStartDoesNotWaitForOutput: the starter's Close during a
// Start whose program writes continuously, to standard output nobody reads or to
// a Stream whose Write never returns, ends the launch at once: nothing will read
// that output, so it does not hold up the container's removal.
func TestStarterCloseDuringAStartDoesNotWaitForOutput(t *testing.T) {
	for _, tt := range []struct {
		name, script string
		stream       bool
	}{
		{"standard output", "while :; do head -c 100000 /dev/zero; sleep 0.05; done", false},
		{"a blocked Stream", "while :; do head -c 100000 /dev/zero >&2; sleep 0.05; done", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
			cmd := workspace.Command{Args: []string{"sh", "-c", tt.script}}
			if tt.stream {
				cmd.Stream = newBlockingStream(t)
			}
			// The launch is held at its first look at the container's state, so the
			// program runs and the Start has not returned.
			hd := h.holdNext("inspect")
			res := make(chan error, 1)
			go func() {
				_, err := s.Start(context.Background(), cmd)
				res <- err
			}()
			hd.arrived(t)
			time.Sleep(500 * time.Millisecond) // the pipes fill
			// Under the five seconds the fake's removal of a container whose
			// client is blocked takes, and under copyWait.
			var cerr error
			boundedly(t, 3*time.Second, "the starter's Close", func() { cerr = s.Close() })
			if cerr != nil {
				t.Errorf("Close = %v", cerr)
			}
			if err := <-res; !errors.Is(err, fs.ErrClosed) {
				t.Errorf("Start = %v, want fs.ErrClosed", err)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterAHealthyStreamGetsTheLaddersOutput: a Stream that takes what it is
// given gets everything the program writes while the ladder ends it, however
// much longer the ladder is than the wait for a Stream.
func TestStarterAHealthyStreamGetsTheLaddersOutput(t *testing.T) {
	const script = "trap 'echo int >&2' INT; trap 'echo term >&2' TERM; echo ready >&2; while :; do sleep 0.05; done"
	shortCopyWait(t)
	old := grace
	grace = 500 * time.Millisecond // SIGTERM comes after the wait for a Stream
	t.Cleanup(func() { grace = old })
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
	k := &keeping{}
	p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", script}, Stream: k})
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !strings.Contains(k.text(), "ready"); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the program never said it was ready")
		}
	}
	boundedly(t, 15*time.Second, "Close", func() { p.Close() })
	for _, want := range []string{"int\n", "term\n"} {
		if got := k.text(); !strings.Contains(got, want) {
			t.Errorf("the stream got %q, lacks %q", got, want)
		}
	}
	noTrace(t, h, lockDir)
}
