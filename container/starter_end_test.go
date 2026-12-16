package container

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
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
