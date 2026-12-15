package checkout

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// withFailingOverlay gives the rw place p an overlay cache whose volume removal the
// fixture's docker fails, so the place's caches cannot all be removed.
func withFailingOverlay(t *testing.T, p *rwPlaced) {
	t.Helper()
	mf := mustManifest(t, p.dir)
	mf.Caches = append(mf.Caches, ManifestCache{Ecosystem: "go", Name: "mod", Volume: mf.ContainerName + "-ov-0"})
	if err := WriteManifest(p.dir, mf); err != nil {
		t.Fatal(err)
	}
	fd := p.sd.packDocker.fakeDocker
	fd.rules = append([]fakeRule{{has: "volume rm -f", err: errors.New("docker cannot remove the volume")}}, fd.rules...)
}

// TestRWAbandonUnpackedDisablesBeforeACacheRemovalFails: an abandon of an unpacked
// rw place whose overlay volume cannot be removed still disables the repository the
// session made, and returns the cache's error (a retry removes the cache).
func TestRWAbandonUnpackedDisablesBeforeACacheRemovalFails(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	withFailingOverlay(t, p)
	p.stop(t)
	p.release(t)

	_, err := p.m.Abandon(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "docker cannot remove the volume") {
		t.Fatalf("Abandon = %v, want the cache's removal error", err)
	}
	requireDisabled(t, p, head)
}

// TestRWAbandonPackedDisablesBeforeACacheRemovalFails is the same for an abandon
// whose work is packed: the session's repository is disabled, and the cache's
// removal error is returned.
func TestRWAbandonPackedDisablesBeforeACacheRemovalFails(t *testing.T) {
	ctx := context.Background()
	p := newRWPlaced(t, nil)
	p.setPacked(t, false)
	nested := filepath.Join(p.app, "newrepo")
	newRepo(t, p.g, nested)
	head := filepath.Join(nested, ".git", "HEAD")
	withFailingOverlay(t, p)
	p.stop(t)
	p.release(t)

	_, err := p.m.Abandon(ctx, p.id)
	if err == nil || !strings.Contains(err.Error(), "docker cannot remove the volume") {
		t.Fatalf("Abandon = %v, want the cache's removal error", err)
	}
	requireDisabled(t, p, head)
}
