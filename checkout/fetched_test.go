package checkout

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// putTree writes files under dir, a name ending "@" a link to its content.
func putTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		p, link := strings.CutSuffix(filepath.Join(dir, name), "@")
		if !link {
			writeFile(t, p, files[name])
			continue
		}
		mkdir(t, filepath.Dir(p))
		symlink(t, files[name], p)
	}
}

// stage plans a fetch's staged cache of the files, with index/** replaced.
func stage(t *testing.T, files map[string]string) ingestPlan {
	t.Helper()
	staging := t.TempDir()
	putTree(t, filepath.Join(staging, "cache"), files)
	plan, err := planIngest(staging, []ingestCache{{Name: "cache", StagingName: "cache", PlacePath: "/c", Replace: []string{"index/**"}, Writable: true}}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// holdsFiles fails the test unless dir holds each file with its content, "" for
// a file that is not there.
func holdsFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if content == "" && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("%s is there: %q, %v", name, got, err)
		} else if content != "" && string(got) != content {
			t.Errorf("%s = %q, %v; want %q", name, got, err, content)
		}
	}
}

// entriesOf is every entry under dir: a directory, a link and its target, or a
// file with its mode and content.
func entriesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.IsDir():
			got[rel] = "directory"
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			got[rel] = "link to " + target
			return err
		default:
			fi, err := d.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			got[rel] = fi.Mode().Perm().String() + " " + string(data)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The kept layer is what IngestScript leaves in a place that held the same: the
// same staged entries over the same tree, by the script under /bin/sh and by
// keepFetched with a host's cache that holds nothing.
func TestKeepingFollowsTheIngestScript(t *testing.T) {
	start := map[string]string{
		"old/file": "old", "index/file": "old",
		"wasdir/inner": "old", "index/wasdir/inner": "old",
		"wasfile": "old", "index/wasfile": "old",
		"old/ln": "old", "index/ln@": "../old/file",
		"lnwasdir/inner": "old", "index/lnwasdir/inner": "old",
		"via@": "old", "index/via@": "../old",
		"gone@": "missing", "index/gone@": "missing",
	}
	plan := stage(t, map[string]string{
		"new/file": "new", "old/new": "new", // new files
		"old/file": "new", "index/file": "new", // an existing file, kept and replaced
		"wasdir": "new", "index/wasdir": "new", // a file where a directory is
		"wasfile/inner": "new", "index/wasfile/inner": "new", // a directory where a file is
		"ln@": "new/file", "old/ln@": "file", "index/ln@": "file", // links
		"lnwasdir@": "old", "index/lnwasdir@": "../old", // a link where a directory is
		"via/below": "new", "index/via/below": "new", // entries below a link
		"gone": "new", "index/gone": "new", // a file where a link leads nowhere
	})
	place, kept := filepath.Join(t.TempDir(), "place"), filepath.Join(t.TempDir(), fetchedDir, "cache")
	putTree(t, place, start)
	putTree(t, kept, start)
	if out, status := ingInPlace(t, plan, place); status != 0 {
		t.Fatalf("IngestScript: exit %d, %q", status, out)
	}
	if err := keepFetched(kept, "", plan.Caches[0]); err != nil {
		t.Fatal(err)
	}
	want, got := entriesOf(t, place), entriesOf(t, kept)
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("%s: kept %q, the script left %q", name, got[name], want[name])
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: kept %q, the script left nothing", name, got[name])
		}
	}
	// And the rule is the one meant.
	holdsFiles(t, kept, map[string]string{"old/file": "old", "index/file": "new", "index/gone": "new", "wasdir/inner": "old", "old/new": "new"})
}

func TestWhatTheHostsCacheHoldsIsNotKept(t *testing.T) {
	host, outside := t.TempDir(), t.TempDir()
	putTree(t, outside, map[string]string{"a": "outside", "deeper/b": "outside"})
	putTree(t, host, map[string]string{"mod/held": "host", "index/held": "host", "afile": "host", "out@": outside, "mod/away@": filepath.Join(outside, "a")})
	plan := stage(t, map[string]string{
		"mod/held": "fetched", "mod/new": "fetched", "index/held": "fetched", "afile/under": "fetched",
		"out/a": "fetched", "out/deeper/b": "fetched", "mod/away": "fetched",
	})
	kept := filepath.Join(t.TempDir(), "cache")
	if err := keepFetched(kept, host, plan.Caches[0]); err != nil {
		t.Fatal(err)
	}
	// What the host holds is left out unless replaced, and so is what is under a
	// file of the host's. A link that leads out of the cache holds nothing.
	holdsFiles(t, kept, map[string]string{"mod/held": "", "mod/new": "fetched", "index/held": "fetched", "afile/under": "",
		"out/a": "fetched", "out/deeper/b": "fetched", "mod/away": "fetched"})

	// A host's cache that cannot be opened holds nothing either.
	kept = filepath.Join(t.TempDir(), "cache")
	if err := keepFetched(kept, filepath.Join(host, "afile"), plan.Caches[0]); err != nil {
		t.Fatal(err)
	}
	holdsFiles(t, kept, map[string]string{"mod/held": "fetched", "afile/under": "fetched"})
}

// A second fetch writes apart and renames: a copy linked before is as it was.
// A file a crash left where keepFetched writes is not copied, and a staged entry
// of the same name is.
func TestASecondFetchLeavesALinkedCopyAlone(t *testing.T) {
	fetched := filepath.Join(t.TempDir(), fetchedDir)
	dir := filepath.Join(fetched, "cache")
	keep := func(files map[string]string) {
		t.Helper()
		if err := keepFetched(dir, "", stage(t, files).Caches[0]); err != nil {
			t.Fatal(err)
		}
	}
	keep(map[string]string{"index/new": "first", "mod/new": "first", "mod/link@": "new", keepTmp: "staged"})
	writeFile(t, filepath.Join(fetched, keepTmp), "left by a crash")
	linked := filepath.Join(t.TempDir(), "linked")
	if err := linkTree(fetched, linked); err != nil {
		t.Fatal(err)
	}
	keep(map[string]string{"index/new": "second", "mod/new": "second", "mod/more": "second"})
	holdsFiles(t, dir, map[string]string{"mod/new": "first", "index/new": "second", "mod/more": "second", keepTmp: "staged"})
	holdsFiles(t, linked, map[string]string{keepTmp: "", "cache/mod/new": "first", "cache/index/new": "first", "cache/mod/more": "", "cache/mod/link": "first", "cache/" + keepTmp: "staged"})
	a, _ := os.Stat(filepath.Join(dir, "mod", "new"))
	b, _ := os.Stat(filepath.Join(linked, "cache", "mod", "new"))
	if !os.SameFile(a, b) {
		t.Error("the copy does not link the files")
	}
}

// An ended place has nothing fetched left, also where its directory stays for
// work that was held or not returned.
func TestAnEndedPlaceKeepsNothingFetched(t *testing.T) {
	f := newDeriveFixture(t)
	writeFile(t, filepath.Join(f.srcDir, fetchedDir, "go-mod", "a"), "x")
	gone := func(dir string, names ...string) {
		t.Helper()
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("the state directory did not stay: %v", err)
		}
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s of the ended place is there: %v", name, err)
			}
		}
	}
	id, _ := f.deriveWork(t)
	gone(f.childDir(id), fetchedDir, fetchedMountedDir)

	a := f.repo(t, "a")
	inHost(t, a, func() { commit(t, f.g, a.Clone, "mine.txt", "not returned\n") })
	if _, err := f.m.Abandon(context.Background(), f.srcID); err != nil {
		t.Fatal(err)
	}
	gone(f.srcDir, fetchedDir)
}

func TestAKeptLayerIsCopiedWhereItCannotBeLinked(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "to")
	writeFile(t, filepath.Join(from, "bin", "tool"), "x\n")
	if err := os.Chmod(filepath.Join(from, "bin", "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	hardLink = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EXDEV} }
	t.Cleanup(func() { hardLink = os.Link })
	if err := linkTree(from, to); err != nil {
		t.Fatal(err)
	}
	holdsFiles(t, to, map[string]string{"bin/tool": "x\n"})
	if fi, err := os.Stat(filepath.Join(to, "bin", "tool")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the copy is %v, %v; want mode 0755", fi, err)
	}
	if err := linkTree(filepath.Join(from, "gone"), filepath.Join(to, "gone")); err != nil {
		t.Errorf("nothing to copy: %v", err)
	}
}

// A run and a derived place get what was fetched into the source when they were
// taken, over the host's cache, and the derived place mounts a copy its own
// fetches do not change.
func TestAKeptLayerLiesOverTheHostsCacheInRunsAndDerivedPlaces(t *testing.T) {
	f := newPlanFixture(t)
	f.m.o.Ecosystems = []ecosystem.Ecosystem{goEcosystem(t, nil)}
	mod := keptDir(t)
	f.m.o.ResolveCache = resolveTo(map[string]string{"mod": mod, "build": keptDir(t)})
	mustUpdate(t, f.srcDir, func(m *Manifest) { m.Ecosystems = []string{"go"} })
	layer := filepath.Join(f.srcDir, fetchedDir, "go-mod")
	writeFile(t, filepath.Join(layer, "a"), "first\n")
	ctx := context.Background()

	rp := f.prepare(t, runPlan)
	writeFile(t, filepath.Join(layer, "later"), "second\n")
	mine := filepath.Join(rp.dir, fetchedDir, "go-mod")
	holdsFiles(t, mine, map[string]string{"a": "first\n", "later": ""})
	cfg, _, err := rp.newStep(ctx, f.m, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.docker.find("lowerdir="+mine+":"+mod+",")) == 0 {
		t.Errorf("no overlay has the run's layer over the host's cache: %v", cfg.Mounts)
	}
	if err := rp.discard(ctx, f.m); err != nil {
		t.Fatal(err)
	}

	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	child, err := f.m.placeDir(made.ID)
	if err != nil {
		t.Fatal(err)
	}
	mounted, adds := filepath.Join(child, fetchedMountedDir), filepath.Join(child, fetchedDir)
	if len(f.docker.find("lowerdir="+filepath.Join(mounted, "go-mod")+":"+mod+",")) == 0 {
		t.Error("the derived place does not mount its copy of the layer")
	}
	for _, dir := range []string{mounted, adds} {
		holdsFiles(t, filepath.Join(dir, "go-mod"), map[string]string{"a": "first\n", "later": "second\n"})
	}
}
