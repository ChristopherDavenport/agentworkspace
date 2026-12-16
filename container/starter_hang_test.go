package container

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// removeWaitFor sets removeWait, the bound of the docker commands a launch
// probes with, for a test.
func removeWaitFor(t *testing.T, d time.Duration) {
	t.Helper()
	old := removeWait
	removeWait = d
	t.Cleanup(func() { removeWait = old })
}

// TestStarterAHungDockerCommandDoesNotHoldCloseUp: a docker create that does not
// return until its context ends, a docker cp and a docker inspect that hang, in
// a Start on a context that never ends, are cancelled by the starter's Close:
// Start returns fs.ErrClosed, Close returns, and nothing is left.
func TestStarterAHungDockerCommandDoesNotHoldCloseUp(t *testing.T) {
	for _, sub := range []string{"create", "cp", "inspect"} {
		t.Run(sub, func(t *testing.T) {
			removeWaitFor(t, 30*time.Second)
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			hd := h.holdNext(sub)
			errc := make(chan error, 1)
			go func() {
				p, err := s.Start(context.Background(), workspace.Command{Args: []string{"/bin/sh", "-c", "sleep 30"}})
				if err == nil {
					p.Close()
				}
				errc <- err
			}()
			hd.arrived(t)
			var cerr error
			boundedly(t, 15*time.Second, "Close", func() { cerr = s.Close() })
			if cerr != nil {
				t.Errorf("Close = %v", cerr)
			}
			select {
			case err := <-errc:
				if !errors.Is(err, fs.ErrClosed) {
					t.Errorf("Start = %v, want fs.ErrClosed", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("Start did not return")
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterAHungProbeIsBounded: a docker cp or docker inspect that does not
// answer ends the Start with an error that says so, within the bound, and
// leaves nothing.
func TestStarterAHungProbeIsBounded(t *testing.T) {
	for _, sub := range []string{"cp", "inspect"} {
		t.Run(sub, func(t *testing.T) {
			removeWaitFor(t, 300*time.Millisecond)
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			h.holdNext(sub)
			var err error
			boundedly(t, 15*time.Second, "Start", func() {
				var p workspace.Process
				if p, err = s.Start(context.Background(), workspace.Command{Args: []string{"/bin/sh", "-c", "sleep 30"}}); err == nil {
					p.Close()
				}
			})
			if err == nil || !strings.Contains(err.Error(), "did not answer") {
				t.Errorf("Start = %v, want an error that docker %s did not answer", err, sub)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterTwoClosesAgree: a second Close, while the first is under way,
// waits for it and returns what it returned, and after it too.
func TestStarterTwoClosesAgree(t *testing.T) {
	for _, tt := range []struct {
		name   string
		rmFail string
	}{{"closed cleanly", ""}, {"a removal fails", "Error response from daemon: removal failed"}} {
		t.Run(tt.name, func(t *testing.T) {
			dir := resolvedTempDir(t)
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
			if _, err := s.Start(context.Background(), workspace.Command{Args: []string{"cat"}}); err != nil {
				t.Fatal(err)
			}
			if tt.rmFail != "" {
				h.set(func(k *hostKnobs) { k.rmFail = tt.rmFail })
			}
			errs := make(chan error, 2)
			for range 2 {
				go func() { errs <- s.Close() }()
			}
			var got []error
			boundedly(t, 30*time.Second, "the two Closes", func() {
				got = append(got, <-errs, <-errs)
			})
			after := s.Close()
			for _, e := range append(got, after) {
				if (e == nil) != (tt.rmFail == "") || (e != nil && e.Error() != got[0].Error()) {
					t.Errorf("Close = %v; the Closes gave %v, %v, then %v", e, got[0], got[1], after)
				}
			}
			if tt.rmFail == "" {
				noTrace(t, h, lockDir)
			}
		})
	}
}
