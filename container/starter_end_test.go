package container

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/internal/lifetime"
)

// shortGrace shortens the ladder's grace for a test.
func shortGrace(t *testing.T) {
	t.Helper()
	old := grace
	grace = 150 * time.Millisecond
	t.Cleanup(func() { grace = old })
}

// noSuchTexts are what docker says of a container that is not there: the
// daemon's, as docker 28 and before print it, and docker 29's.
var noSuchTexts = []struct{ name, text string }{
	{"older daemon", "Error response from daemon: No such container: "},
	{"docker 29", "error: no such object: "},
}

func TestNoSuchContainerIgnoresCase(t *testing.T) {
	for _, tt := range []struct {
		msg  string
		want bool
	}{
		{"Error response from daemon: No such container: abc", true},
		{"Error: No such object: abc", true},
		{"error: no such object: abc", true},
		{"ERROR: NO SUCH CONTAINER: abc", true},
		{"Error response from daemon: container abc is not running", false},
		{"permission denied", false},
	} {
		if got := noSuchContainer(errors.New(tt.msg)); got != tt.want {
			t.Errorf("noSuchContainer(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
	if noSuchContainer(nil) {
		t.Error("noSuchContainer(nil) is true")
	}
}

// TestStarterAContainerRemovedOutsideIsNotAnExitStatus: a container that is gone
// when its process is over, and that the starter did not remove, ends with -1
// and an error that says something outside removed it, whichever way docker says
// it is not there.
func TestStarterAContainerRemovedOutsideIsNotAnExitStatus(t *testing.T) {
	for _, tt := range noSuchTexts {
		t.Run(tt.name, func(t *testing.T) {
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
			h.set(func(k *hostKnobs) {
				if !strings.HasPrefix(tt.text, "Error response") {
					k.noSuchText = tt.text
				}
			})
			p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sleep", "30"}})
			if err != nil {
				t.Fatal(err)
			}
			h.vanish(t)
			status, err := waitFor(t, p)
			if status != -1 || err == nil || !strings.Contains(err.Error(), "outside the starter") {
				t.Errorf("Wait = %d, %v; want -1 and an error that something outside removed the container", status, err)
			}
			p.Close()
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterAContainerGoneAfterTheStartersOwnEnd: when the ladder's last resort
// removes the container, the process's end is the cause the starter ended it for,
// whichever way docker says the container is not there: the timeout, the
// context, and a Close.
func TestStarterAContainerGoneAfterTheStartersOwnEnd(t *testing.T) {
	shortGrace(t)
	for _, tt := range noSuchTexts {
		for _, how := range []string{"timeout", "context", "Close"} {
			t.Run(tt.name+" "+how, func(t *testing.T) {
				h := newHostDocker(t)
				s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
				h.set(func(k *hostKnobs) {
					k.killFail = "Error response from daemon: cannot kill"
					if !strings.HasPrefix(tt.text, "Error response") {
						k.noSuchText = tt.text
					}
				})
				cmd := workspace.Command{Args: []string{"sleep", "30"}}
				ctx := context.Background()
				if how == "timeout" {
					cmd.Timeout = 300 * time.Millisecond
				}
				if how == "context" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
					defer cancel()
				}
				p, err := s.Start(ctx, cmd)
				if err != nil {
					t.Fatal(err)
				}
				if how == "Close" {
					go func() { time.Sleep(300 * time.Millisecond); p.Close() }()
				}
				status, err := waitFor(t, p)
				switch how {
				case "timeout":
					if status != -1 || !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("Wait = %d, %v; want -1 and the deadline's error", status, err)
					}
				case "context":
					if status != -1 || !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("Wait = %d, %v; want -1 and the context's error", status, err)
					}
				default:
					if status != -1 || err != nil {
						t.Errorf("Wait = %d, %v; want -1 and no error", status, err)
					}
				}
				p.Close()
				noTrace(t, h, lockDir)
			})
		}
	}
}

// TestStarterExecSaysWhatEndedIt: an Exec the timeout ended is TimedOut with no
// error; one the caller's context ended is Interrupted beside its error; one the
// starter's Close ended is -1 with an error that is fs.ErrClosed and neither
// flag. When two causes come, the first is the one: the ladder is made slow (a
// docker kill that never delivers, so the container is removed at its end, whichever
// way docker then says it is gone) for the second to arrive while it climbs.
func TestStarterExecSaysWhatEndedIt(t *testing.T) {
	shortGrace(t)
	type result struct {
		out *workspace.Output
		err error
	}
	tests := []struct {
		name    string
		timeout time.Duration
		cancel  time.Duration // the caller's context is cancelled this long after the start; 0 never
		slow    bool          // docker kill fails: the ladder climbs to its last resort
		closeAt time.Duration // the starter is closed then; 0 never
		check   func(t *testing.T, r result)
	}{
		{name: "the timeout", timeout: 300 * time.Millisecond, check: func(t *testing.T, r result) {
			if r.err != nil || !r.out.TimedOut || r.out.Interrupted || r.out.ExitCode != -1 {
				t.Errorf("Exec = %+v, %v; want TimedOut, -1 and no error", r.out, r.err)
			}
		}},
		{name: "the caller's context", cancel: 300 * time.Millisecond, check: func(t *testing.T, r result) {
			if !errors.Is(r.err, context.Canceled) || !r.out.Interrupted || r.out.TimedOut || r.out.ExitCode != -1 {
				t.Errorf("Exec = %+v, %v; want Interrupted, -1 and the context's error", r.out, r.err)
			}
		}},
		{name: "the starter's Close", closeAt: 300 * time.Millisecond, check: func(t *testing.T, r result) {
			if !errors.Is(r.err, fs.ErrClosed) || r.out == nil || r.out.Interrupted || r.out.TimedOut || r.out.ExitCode != -1 {
				t.Errorf("Exec = %+v, %v; want -1, neither flag and fs.ErrClosed", r.out, r.err)
			}
		}},
		{name: "the timeout then the context", timeout: 150 * time.Millisecond, cancel: 350 * time.Millisecond, slow: true, check: func(t *testing.T, r result) {
			if r.err != nil || !r.out.TimedOut || r.out.Interrupted {
				t.Errorf("Exec = %+v, %v; want TimedOut and no error, the timeout was first", r.out, r.err)
			}
		}},
		{name: "the context then the timeout", timeout: 350 * time.Millisecond, cancel: 100 * time.Millisecond, slow: true, check: func(t *testing.T, r result) {
			if !errors.Is(r.err, context.Canceled) || !r.out.Interrupted || r.out.TimedOut {
				t.Errorf("Exec = %+v, %v; want Interrupted and the context's error, the context was first", r.out, r.err)
			}
		}},
		{name: "the timeout then the starters Close", timeout: 150 * time.Millisecond, closeAt: 350 * time.Millisecond, slow: true, check: func(t *testing.T, r result) {
			if r.err != nil || !r.out.TimedOut {
				t.Errorf("Exec = %+v, %v; want TimedOut and no error, the timeout was first", r.out, r.err)
			}
		}},
	}
	for _, tt := range tests {
		for _, text := range noSuchTexts {
			if !tt.slow && text.name != noSuchTexts[0].name {
				continue // the container is not removed, so docker says nothing of it
			}
			t.Run(tt.name+" "+text.name, func(t *testing.T) {
				h := newHostDocker(t)
				s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
				h.set(func(k *hostKnobs) {
					if tt.slow {
						k.killFail = "Error response from daemon: cannot kill"
					}
					if !strings.HasPrefix(text.text, "Error response") {
						k.noSuchText = text.text
					}
				})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tt.cancel > 0 {
					time.AfterFunc(tt.cancel, cancel)
				}
				if tt.closeAt > 0 {
					time.AfterFunc(tt.closeAt, func() { s.Close() })
				}
				var r result
				boundedly(t, 30*time.Second, "Exec", func() {
					r.out, r.err = s.Exec(ctx, workspace.Command{Args: []string{"sleep", "30"}, Timeout: tt.timeout})
				})
				if r.out == nil {
					t.Fatalf("Exec = nil, %v", r.err)
				}
				tt.check(t, r)
				noTrace(t, h, lockDir)
			})
		}
	}
}

// TestStarterCloseAfterALongClosedInput: a process whose input closed a grace ago
// is sent SIGINT at once, and still has its time to shut down at it.
func TestStarterCloseAfterALongClosedInput(t *testing.T) {
	h := newHostDocker(t)
	s, lockDir := openStarter(t, h, starterConfig(resolvedTempDir(t), hostPath()))
	p, err := s.Start(context.Background(), workspace.Command{Args: []string{"sh", "-c", `trap 'sleep 0.1; exit 3' INT; echo up; while :; do sleep 0.05; done`}})
	if err != nil {
		t.Fatal(err)
	}
	if line, err := readLine(p.Stdout()); err != nil || !strings.HasPrefix(line, "up") {
		t.Fatalf("first line = %q, %v", line, err)
	}
	cp := p.(*containerProcess)
	cp.stdin = lifetime.ClosedInput(cp.stdin, time.Now().Add(-grace))
	began := time.Now()
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if took := time.Since(began); took >= grace {
		t.Errorf("Close took %v, a grace (%v) for an input closed that long ago", took, grace)
	}
	if status, err := waitFor(t, p); status != 3 || err != nil {
		t.Errorf("Wait = %d, %v; want the program's own 3", status, err)
	}
	noTrace(t, h, lockDir)
}
