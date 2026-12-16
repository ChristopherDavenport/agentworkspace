package container

import (
	"bytes"
	"context"
	"errors"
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
			t.Errorf("Wait = %d, %v", status, werr)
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
		if err != nil || out.ExitCode != 0 {
			t.Errorf("Exec = %+v, %v", out, err)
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
