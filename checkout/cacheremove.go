package checkout

// The removal of a place's ecosystem caches at an end. A cache holds no work, so
// it goes whenever its place's container is gone, at every end, even when the
// state directory or the place's other overlays are kept for work (docs/checkout.md,
// Caches). Every end path calls removeCaches once its container is ended and
// before it keeps or removes any overlay, so a kept overlay is never judged with a
// cache's upper directory among the overlays.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// removeCaches removes the caches of the place whose manifest is mf, which is the
// state directory dir's. For each cache not yet Removed it removes the overlay
// volume the record names, the upper and work directories of that overlay, and the
// cache's own directory (Dir: a per-place cache, or the empty lower of an overlay
// whose host directory is missing). A shared cache's HostDir is never removed, and
// a record with neither Volume nor Dir has nothing of the place's. A record that
// names a volume or a directory the place does not own is an error, and nothing is
// removed for that cache. A cache that is removed is marked Removed in mf and in
// dir's manifest (when there is one), so a second call does nothing for it. The
// caches and overlays directories go when they are empty. A cache whose removal
// failed stays unmarked for a later call, and each error is collected.
func removeCaches(ctx context.Context, d container.Docker, dir string, mf *Manifest) error {
	var errs []error
	marked := false
	for i, c := range mf.Caches {
		if c.Removed || (c.Volume == "" && c.Dir == "") {
			continue
		}
		if err := removeCache(ctx, d, dir, mf, c); err != nil {
			errs = append(errs, err)
			continue
		}
		mf.Caches[i].Removed = true
		marked = true
	}
	if marked {
		if err := markCachesRemoved(dir, mf); err != nil {
			errs = append(errs, err)
		}
	}
	// A directory that is not empty stays; one that is gone needs no removal.
	os.Remove(filepath.Join(dir, cachesDir))
	os.Remove(filepath.Join(dir, overlaysDir))
	return errors.Join(errs...)
}

// removeCache removes what one cache c of the place mf holds, as removeCaches
// says. Every name is checked before anything is removed.
func removeCache(ctx context.Context, d container.Docker, dir string, mf *Manifest, c ManifestCache) error {
	what := "cache " + c.Ecosystem + "/" + c.Name
	var n string
	if c.Volume != "" {
		var ok bool
		n, ok = strings.CutPrefix(c.Volume, mf.ContainerName+"-ov-")
		if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
			return fmt.Errorf("checkout: %s names the volume %q, which is not an overlay volume of the place", what, c.Volume)
		}
	}
	if c.Dir != "" && !insideDir(c.Dir, filepath.Join(dir, cachesDir)) {
		return fmt.Errorf("checkout: %s names the directory %s, which is not under the place's caches", what, c.Dir)
	}
	if c.Volume != "" {
		if _, err := runDocker(ctx, d, nil, "volume", "rm", "-f", c.Volume); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			return fmt.Errorf("checkout: remove the volume of %s: %w", what, err)
		}
		if err := wipeOverlayDir(ctx, d, mf.ImageID, filepath.Join(dir, overlaysDir, n)); err != nil {
			return fmt.Errorf("checkout: %s: %w", what, err)
		}
	}
	if c.Dir != "" {
		if err := removeTree(c.Dir); err != nil {
			return fmt.Errorf("checkout: remove the directory of %s: %w", what, err)
		}
	}
	return nil
}

// insideDir is whether p lies strictly under root, after both are cleaned.
func insideDir(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// markCachesRemoved sets Removed in dir's manifest on each cache of mf that is
// removed. A place whose manifest was never written has none to mark.
func markCachesRemoved(dir string, mf *Manifest) error {
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return UpdateManifest(dir, func(d *Manifest) {
		for _, c := range mf.Caches {
			if !c.Removed {
				continue
			}
			for j := range d.Caches {
				if d.Caches[j].Ecosystem == c.Ecosystem && d.Caches[j].Name == c.Name {
					d.Caches[j].Removed = true
				}
			}
		}
	})
}
