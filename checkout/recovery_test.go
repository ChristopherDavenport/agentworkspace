package checkout

import (
	"context"
	"os"
	"strings"
	"testing"
)

// sha256a is the content id the fake docker gives every image it inspects.
var sha256a = "sha256:" + strings.Repeat("a", 64)

// TestACrashAfterTheOverlaysIsUnmadeWithThemWiped makes a place whose overlay
// volume is made and whose container cannot be made (run fails), and whose
// unmake cannot finish in the process either (the volume removal and the wipe
// fail): the process is taken to have died there. The manifest must hold the
// image's content id by then, and a later sweep wipes the overlay through that
// id and unmakes the place.
func TestACrashAfterTheOverlaysIsUnmadeWithThemWiped(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	f.docker.rules = append([]fakeRule{
		{has: "run -d --init", exit: 1},
		{has: "volume rm -f", exit: 1},
		{has: "run --rm", exit: 1},
	}, f.docker.rules...)
	if _, err := f.m.Make(ctx, makeRequest(f.ws)); err == nil {
		t.Fatal("Make with a container that does not start succeeded")
	}
	dir := onlyPlace(t, f.state)
	mf := mustManifest(t, dir)
	if mf.ImageID != sha256a {
		t.Fatalf("manifest ImageID = %q, want the image's content id %s", mf.ImageID, sha256a)
	}
	if mf.Made || mf.ContainerID != "" {
		t.Fatalf("manifest Made=%t ContainerID=%q, want an unmade place with no container", mf.Made, mf.ContainerID)
	}
	if len(f.docker.volumesLeft()) == 0 {
		t.Fatal("no overlay volume was made before the failure")
	}

	// The process is gone and the next one runs docker again.
	f.docker.rules = f.docker.rules[3:]
	wipesBefore := len(f.docker.find("run --rm --user 0:0"))
	out, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(out) != 1 || out[0].Action != sweepUnmade {
		t.Fatalf("Sweep = %+v, want one place unmade", out)
	}
	if left := f.docker.volumesLeft(); len(left) != 0 {
		t.Errorf("overlay volumes left after the sweep: %v", left)
	}
	wipes := f.docker.find("run --rm --user 0:0")[wipesBefore:]
	if len(wipes) != 1 || !strings.Contains(wipes[0], sha256a) {
		t.Errorf("the sweep's overlay wipe ran %v, want one through the image id %s", wipes, sha256a)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the place's directory is kept: %v", err)
	}
}
