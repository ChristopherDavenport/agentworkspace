//go:build unix

package checkout

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// lockedAtRemove is a container.Docker that holds a container's lock at the name
// lookup that container.Remove makes before it takes that lock, as another process
// would, so the Remove is refused with container.ErrLocked. The lock is held until
// the test ends.
type lockedAtRemove struct {
	container.Docker
	lockDir string
	held    *os.File
}

func (l *lockedAtRemove) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if name := nameFilter(args); l.held == nil && len(args) > 0 && args[0] == "ps" && name != "" {
		f, err := os.OpenFile(filepath.Join(l.lockDir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return -1, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			return -1, err
		}
		l.held = f
	}
	return l.Docker.Run(ctx, args, stdin, stdout, stderr)
}

// TestRemovingAContainerAnotherProcessHoldsIsBusy sweeps a place whose container
// another process holds the lock of, as the removal takes it. The place is not
// unmade or rerun: its action is busy, with no error, and nothing is touched. It
// has two cases: an unfinished Make's container, removed by unmake, and a stopped
// container of a made place, removed before the place is rerun.
func TestRemovingAContainerAnotherProcessHoldsIsBusy(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name    string
		stopped bool
	}{
		{"an unfinished make's container", false},
		{"a stopped container of a made place", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _, sd := newSweepFixture(t)
			id, dir := madePlace(t, f)
			mf := mustManifest(t, dir)
			crashed(t, f, id)
			if tt.stopped {
				sd.setRunning(mf.ContainerName, false)
			} else if err := UpdateManifest(dir, func(d *Manifest) { d.Made = false }); err != nil {
				t.Fatal(err)
			}
			lockDir, err := filepath.EvalSymlinks(f.m.o.LockDir)
			if err != nil {
				t.Fatal(err)
			}
			hook := &lockedAtRemove{Docker: sd, lockDir: lockDir}
			t.Cleanup(func() {
				if hook.held != nil {
					hook.held.Close()
				}
			})
			f.m.o.Docker = hook
			before := manifestBytes(t, dir)

			out, err := f.m.Sweep(ctx)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if hook.held == nil {
				t.Fatal("the container's lock was never taken, so the removal was not refused")
			}
			if len(out) != 1 || out[0].ID != id || out[0].Action != sweepBusy || out[0].Err != "" {
				t.Fatalf("Sweep = %+v, want the place busy with no error", out)
			}
			if manifestBytes(t, dir) != before {
				t.Error("the busy place's manifest was changed")
			}
			if _, err := os.Stat(dir); err != nil {
				t.Errorf("the busy place's directory: %v", err)
			}
			if !sd.has(mf.ContainerName) {
				t.Error("the busy place's container was removed")
			}
			if f.m.holds(id) {
				t.Error("the busy place is held by the maker")
			}
		})
	}
}
