package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ccFile makes the file p, and its directories.
func ccFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ccExists is whether p exists.
func ccExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// ccVolume makes the volume name in the fake docker, as an overlay make does.
func ccVolume(t *testing.T, f *fakeDocker, name string) {
	t.Helper()
	if _, err := f.Run(context.Background(), []string{"volume", "create", "--driver", "local", name}, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// TestRemoveCachesRemovesEachCacheAndKeepsWhatIsNotOne has an overlay cache with its
// volume and upper and work directories, an overlay cache whose host directory is
// missing, a per-place cache, and a bind of a shared host directory. The removal takes
// the three cache volumes and directories, and leaves the outside overlay, the shared
// host directory and the manifest's other records alone. A second removal is a no-op.
func TestRemoveCachesRemovesEachCacheAndKeepsWhatIsNotOne(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	dir := t.TempDir()
	name := placePrefix + "aaaaaaaaaaaa"
	host := filepath.Join(t.TempDir(), "host")
	lower := filepath.Join(dir, cachesDir, "go-mod2-lower")
	per := filepath.Join(dir, cachesDir, "go-build")
	ccFile(t, filepath.Join(host, "keep.txt"))
	ccFile(t, filepath.Join(per, "obj.txt"))
	ccFile(t, filepath.Join(dir, overlaysDir, "1", "upper", "a.txt"))
	ccFile(t, filepath.Join(dir, overlaysDir, "2", "work", "b.txt"))
	ccFile(t, filepath.Join(dir, overlaysDir, "0", "upper", "outside.txt"))
	if err := os.MkdirAll(lower, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{name + "-ov-0", name + "-ov-1", name + "-ov-2"} {
		ccVolume(t, f.docker, v)
	}
	mf := &Manifest{Version: manifestVersion, ContainerName: name, ImageID: "img", OutsideUpper: filepath.Join(dir, overlaysDir, "0", "upper"),
		Caches: []ManifestCache{
			{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, HostDir: host, Volume: name + "-ov-1"},
			{Ecosystem: "go", Name: "mod2", Access: "shared", Overlay: true, HostDir: filepath.Join(t.TempDir(), "gone"), HostMissing: true, Volume: name + "-ov-2", Dir: lower},
			{Ecosystem: "go", Name: "build", Access: "per-place", Dir: per},
			{Ecosystem: "go", Name: "ro", Access: "shared", HostDir: host},
		}}
	if err := WriteManifest(dir, *mf); err != nil {
		t.Fatal(err)
	}

	if err := removeCaches(ctx, f.docker, dir, mf); err != nil {
		t.Fatalf("removeCaches: %v", err)
	}
	requireCalls(t, f.docker, "volume rm -f "+name+"-ov-1", true)
	requireCalls(t, f.docker, "volume rm -f "+name+"-ov-2", true)
	requireCalls(t, f.docker, "volume rm -f "+name+"-ov-0", false)
	if left := f.docker.volumesLeft(); !slices.Equal(left, []string{name + "-ov-0"}) {
		t.Errorf("volumes left = %v, want only the outside overlay", left)
	}
	for _, p := range []string{filepath.Join(dir, overlaysDir, "1"), filepath.Join(dir, overlaysDir, "2"), lower, per, filepath.Join(dir, cachesDir)} {
		if ccExists(p) {
			t.Errorf("%s is kept", p)
		}
	}
	if !ccExists(filepath.Join(dir, overlaysDir, "0", "upper", "outside.txt")) {
		t.Error("the outside overlay's upper directory was removed")
	}
	if !ccExists(filepath.Join(host, "keep.txt")) {
		t.Error("a shared host directory was removed")
	}
	want := []bool{true, true, true, false}
	for i, c := range mf.Caches {
		if c.Removed != want[i] {
			t.Errorf("cache %s: Removed = %t, want %t", c.Name, c.Removed, want[i])
		}
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range got.Caches {
		if c.Removed != want[i] {
			t.Errorf("the manifest's cache %s: Removed = %t, want %t", c.Name, c.Removed, want[i])
		}
	}

	before := len(f.docker.find("volume rm"))
	if err := removeCaches(ctx, f.docker, dir, mf); err != nil {
		t.Fatalf("a second removeCaches: %v", err)
	}
	if after := len(f.docker.find("volume rm")); after != before {
		t.Errorf("a second removeCaches ran %d docker volume rm commands, want none", after-before)
	}
}

// TestRemoveCachesIgnoresAVolumeThatIsGone has the cache's volume already gone: docker
// says so, and the removal still marks the cache removed.
func TestRemoveCachesIgnoresAVolumeThatIsGone(t *testing.T) {
	f := newDockerFixture(t)
	dir := t.TempDir()
	name := placePrefix + "bbbbbbbbbbbb"
	vol := name + "-ov-1"
	f.docker.rules = append([]fakeRule{{has: "volume rm -f " + vol, err: errors.New("Error: No such volume: " + vol)}}, f.docker.rules...)
	mf := &Manifest{Version: manifestVersion, ContainerName: name, ImageID: "img",
		Caches: []ManifestCache{{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, Volume: vol}}}
	if err := WriteManifest(dir, *mf); err != nil {
		t.Fatal(err)
	}
	if err := removeCaches(context.Background(), f.docker, dir, mf); err != nil {
		t.Fatalf("a volume that is gone failed the removal: %v", err)
	}
	if !mf.Caches[0].Removed {
		t.Error("the cache whose volume is gone is not marked removed")
	}
}

// TestRemoveCachesRefusesWhatThePlaceDoesNotOwn has a volume the place did not make
// and a directory outside its caches: each is an error, and nothing is removed for it.
func TestRemoveCachesRefusesWhatThePlaceDoesNotOwn(t *testing.T) {
	f := newDockerFixture(t)
	dir := t.TempDir()
	name := placePrefix + "cccccccccccc"
	outside := filepath.Join(t.TempDir(), "mine")
	ccFile(t, filepath.Join(outside, "keep.txt"))
	mf := &Manifest{Version: manifestVersion, ContainerName: name, ImageID: "img", Caches: []ManifestCache{
		{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, Volume: "other-ov-1"},
		{Ecosystem: "go", Name: "build", Access: "per-place", Dir: outside},
	}}
	if err := removeCaches(context.Background(), f.docker, dir, mf); err == nil {
		t.Fatal("removeCaches named nothing it refused")
	}
	requireCalls(t, f.docker, "other-ov-1", false)
	if !ccExists(filepath.Join(outside, "keep.txt")) {
		t.Error("a directory outside the caches was removed")
	}
	if mf.Caches[0].Removed || mf.Caches[1].Removed {
		t.Errorf("a refused cache is marked removed: %+v", mf.Caches)
	}
}

// TestCachesGoAtAnEndWhateverIsKept ends a clone place whose repository a has work in
// no saved bundle, so its clone and its outside overlay are kept. Its caches, the
// overlay volume and its upper and work directories, and the per-place directory, are
// removed all the same, and the outside overlay stays.
func TestCachesGoAtAnEndWhateverIsKept(t *testing.T) {
	for _, end := range []string{"return", "abandon"} {
		t.Run(end, func(t *testing.T) {
			ctx := context.Background()
			f, pd, dir, _, _ := packFixture(t)
			id := filepath.Base(dir)
			name := mustManifest(t, dir).ContainerName
			up0 := filepath.Join(dir, overlaysDir, "0", "upper")
			per := filepath.Join(dir, cachesDir, "go-build")
			ccFile(t, filepath.Join(up0, "outside.txt"))
			ccFile(t, filepath.Join(dir, overlaysDir, "1", "upper", "cache.txt"))
			ccFile(t, filepath.Join(per, "obj.txt"))
			// The Make made the outside overlay, name-ov-0, already.
			ccVolume(t, f.docker, name+"-ov-1")
			if err := UpdateManifest(dir, func(d *Manifest) {
				d.OutsideUpper = up0
				d.Caches = []ManifestCache{
					{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, Volume: name + "-ov-1"},
					{Ecosystem: "go", Name: "build", Access: "per-place", Dir: per},
				}
				d.Repos[0].Landed, d.Repos[0].Committed = true, "failed: the commit could not be made"
				d.Repos[1].Landed, d.Repos[1].Committed = true, "clean"
			}); err != nil {
				t.Fatal(err)
			}
			pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
				if isKill(joined) {
					return 0, "", true
				}
				return 0, "", false
			}

			var err error
			if end == "return" {
				_, err = f.m.Return(ctx, id)
			} else {
				_, err = f.m.Abandon(ctx, id)
			}
			if err != nil {
				t.Fatalf("%s: %v", end, err)
			}
			requireCalls(t, f.docker, "volume rm -f "+name+"-ov-1", true)
			requireCalls(t, f.docker, "volume rm -f "+name+"-ov-0", false)
			if left := f.docker.volumesLeft(); !slices.Equal(left, []string{name + "-ov-0"}) {
				t.Errorf("volumes left = %v, want only the outside overlay", left)
			}
			if ccExists(filepath.Join(dir, overlaysDir, "1")) || ccExists(per) || ccExists(filepath.Join(dir, cachesDir)) {
				t.Error("a cache is kept with the place's work")
			}
			if !ccExists(filepath.Join(up0, "outside.txt")) {
				t.Error("the outside overlay with work was removed")
			}
			got := mustManifest(t, dir)
			if !got.Ended {
				t.Error("the place is not ended")
			}
			for _, c := range got.Caches {
				if !c.Removed {
					t.Errorf("cache %s is not marked removed", c.Name)
				}
			}
		})
	}
}

// TestDiscardsDoNotListACache has a place whose outside overlay holds a stray file and
// whose cache overlay holds a file of its own: the discards list the stray file alone.
func TestDiscardsDoNotListACache(t *testing.T) {
	f, _, dir, _, _ := packFixture(t)
	id := filepath.Base(dir)
	name := mustManifest(t, dir).ContainerName
	up0 := filepath.Join(dir, overlaysDir, "0", "upper")
	ccFile(t, filepath.Join(up0, "stray.txt"))
	ccFile(t, filepath.Join(dir, overlaysDir, "1", "upper", "cache.txt"))
	if err := UpdateManifest(dir, func(d *Manifest) {
		d.OutsideUpper = up0
		d.Caches = []ManifestCache{{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, Volume: name + "-ov-1"}}
	}); err != nil {
		t.Fatal(err)
	}
	dl, err := f.m.Discards(context.Background(), id)
	if err != nil {
		t.Fatalf("Discards: %v", err)
	}
	got := fmt.Sprint(dl)
	if !strings.Contains(got, "stray.txt") {
		t.Errorf("Discards = %s, want the stray file", got)
	}
	if strings.Contains(got, "cache.txt") {
		t.Errorf("Discards = %s lists a cache's file", got)
	}
}

// TestAFailedMakeRemovesItsCacheVolume makes a place whose container does not run,
// after its cache overlay is made. The failed Make's unmake leaves no volume and no
// state directory.
func TestAFailedMakeRemovesItsCacheVolume(t *testing.T) {
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": build}))
	f.docker.rules = append([]fakeRule{{has: "run -d --init", exit: 1}}, f.docker.rules...)
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err == nil {
		t.Fatal("Make with a container that does not run returned nil")
	}
	if len(f.docker.find("volume create")) == 0 {
		t.Fatal("no volume was made, so the test proves nothing")
	}
	if left := f.docker.volumesLeft(); len(left) != 0 {
		t.Errorf("volumes left after a failed Make: %v", left)
	}
	entries, err := os.ReadDir(f.state)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		// The maker's own lock file is the state directory's; no place is left.
		if e.Name() != "lock" {
			t.Errorf("%s is kept after a failed Make", e.Name())
		}
	}
}
