package checkout

import (
	"archive/tar"
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// ingWrite writes content at rel under root, making its directories.
func ingWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ingMkfifo makes a FIFO at p, its parent existing, or skips the test where the
// host refuses one.
func ingMkfifo(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
		t.Skipf("mkfifo refuses a FIFO here: %v: %s", err, out)
	}
}

// ingPlanBounded is planIngest, failing the test if it does not return within two
// seconds: a walk that blocked on a FIFO, a socket or a link would hang.
func ingPlanBounded(t *testing.T, staging string, caches []ingestCache, b ingestBounds) (ingestPlan, error) {
	t.Helper()
	type result struct {
		plan ingestPlan
		err  error
	}
	done := make(chan result, 1)
	go func() {
		p, err := planIngest(staging, caches, b)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		return r.plan, r.err
	case <-time.After(2 * time.Second):
		t.Fatal("planIngest did not return within 2s: it blocked on a FIFO, a socket or a link")
		return ingestPlan{}, nil
	}
}

// ingRels is the entries' paths of a planned cache, in plan order.
func ingRels(pc ingestPlanCache) []string {
	var out []string
	for _, e := range pc.Entries {
		out = append(out, e.Rel)
	}
	return out
}

// ingEntry is the entry of a planned cache at rel, failing the test when none is.
func ingEntry(t *testing.T, pc ingestPlanCache, rel string) ingestEntry {
	t.Helper()
	for _, e := range pc.Entries {
		if e.Rel == rel {
			return e
		}
	}
	t.Fatalf("no entry %q in the plan; entries %v", rel, ingRels(pc))
	return ingestEntry{}
}

func TestIngestWalksOnlyTheNamedCache(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "stray", "at the staging root")
	ingWrite(t, staging, "cargo/index/ab/cargo", "idx")
	ingWrite(t, staging, "other/f", "not requested")

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "cargo", StagingName: "cargo", PlacePath: "/home/agent/.cargo/registry", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Caches) != 1 {
		t.Fatalf("%d caches planned, want 1", len(plan.Caches))
	}
	pc := plan.Caches[0]
	want := []string{"index", "index/ab", "index/ab/cargo"}
	if got := ingRels(pc); !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	if pc.Incomplete {
		t.Errorf("Incomplete = true with notes %v, want a complete cache", pc.Notes)
	}
	if pc.Root != filepath.Join(staging, "cargo") {
		t.Errorf("Root = %s, want the cache's staged directory", pc.Root)
	}
}

func TestIngestSkipsAFIFOAndASocketWithoutBlocking(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/ok.txt", "ok")
	ingMkfifo(t, filepath.Join(staging, "c", "pipe"))

	// A socket's path is short, so it is listened on in a short directory and
	// renamed into the staging: the listener stays open until the plan is made.
	short, err := os.MkdirTemp("", "ingsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	ln, err := net.Listen("unix", filepath.Join(short, "s"))
	if err != nil {
		t.Skipf("the host refuses a unix socket: %v", err)
	}
	defer ln.Close()
	if err := os.Rename(filepath.Join(short, "s"), filepath.Join(staging, "c", "sock")); err != nil {
		t.Fatal(err)
	}

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	if want := []string{"ok.txt"}; !slices.Equal(ingRels(pc), want) {
		t.Fatalf("entries = %v, want %v: the FIFO and the socket are not brought", ingRels(pc), want)
	}
	if !pc.Incomplete {
		t.Fatal("Incomplete = false, want true: a FIFO and a socket were left out")
	}
	notes := strings.Join(pc.Notes, "\n")
	for _, w := range []string{"a FIFO", "a socket"} {
		if !strings.Contains(notes, w) {
			t.Errorf("notes %q do not name %s", notes, w)
		}
	}
}

func TestIngestKeepsALinkAndRewritesAStagingTarget(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/a.txt", "A")
	for _, l := range []struct{ name, target string }{
		{"inplace", "/fetch/staging/c/a.txt"},
		{"dir", "/fetch/staging/c"},
		{"rel", "a.txt"},
		{"abs", "/usr/share/x"},
		{"sib", "/fetch/staging/cx/y"},
	} {
		if err := os.Symlink(l.target, filepath.Join(staging, "c", l.name)); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/home/agent/.cache/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	want := map[string]string{
		"inplace": "/home/agent/.cache/c/a.txt",
		"dir":     "/home/agent/.cache/c",
		"rel":     "a.txt",
		"abs":     "/usr/share/x",
		"sib":     "/fetch/staging/cx/y",
	}
	for name, target := range want {
		e := ingEntry(t, pc, name)
		if e.Kind != ingestLink {
			t.Errorf("%s: kind %v, want a link", name, e.Kind)
		}
		if e.Target != target {
			t.Errorf("%s: target = %q, want %q", name, e.Target, target)
		}
	}
	if pc.Incomplete {
		t.Errorf("Incomplete = true with notes %v", pc.Notes)
	}
}

func TestIngestRewriteLink(t *testing.T) {
	for _, tc := range []struct{ target, cache, place, want string }{
		{"/fetch/staging/c/x/y", "c", "/home/a/.c", "/home/a/.c/x/y"},
		{"/fetch/staging/c", "c", "/home/a/.c", "/home/a/.c"},
		{"/fetch/staging/c", "c", "/", "/"},
		{"/fetch/staging/c/x", "c", "/", "/x"},
		{"/fetch/staging/cx", "c", "/p", "/fetch/staging/cx"},
		{"/fetch/staging/d/x", "c", "/p", "/fetch/staging/d/x"},
		{"relative/x", "c", "/p", "relative/x"},
		{"/usr/lib", "c", "/p", "/usr/lib"},
	} {
		if got := rewriteLink(tc.target, tc.cache, tc.place); got != tc.want {
			t.Errorf("rewriteLink(%q, %q, %q) = %q, want %q", tc.target, tc.cache, tc.place, got, tc.want)
		}
	}
}

func TestIngestDoesNotFollowALinkOut(t *testing.T) {
	outside := t.TempDir()
	ingWrite(t, outside, "secret", "S")
	ingMkfifo(t, filepath.Join(outside, "pipe"))

	staging := t.TempDir()
	ingWrite(t, staging, "c/keep", "k")
	for _, l := range []struct{ name, target string }{
		{"out", outside},
		{"sec", filepath.Join(outside, "secret")},
		{"pipe-link", filepath.Join(outside, "pipe")},
	} {
		if err := os.Symlink(l.target, filepath.Join(staging, "c", l.name)); err != nil {
			t.Fatal(err)
		}
	}
	// A staged cache that is itself a link out of the staging directory.
	if err := os.Symlink(outside, filepath.Join(staging, "ln")); err != nil {
		t.Fatal(err)
	}

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
		{Name: "ln", StagingName: "ln", PlacePath: "/p/ln", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	c := plan.Caches[0]
	want := []string{"keep", "out", "pipe-link", "sec"}
	if got := ingRels(c); !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v: nothing under a linked directory is brought", got, want)
	}
	if k := ingEntry(t, c, "keep").Kind; k != ingestFile {
		t.Errorf("keep: kind %v, want a file", k)
	}
	for _, name := range []string{"out", "pipe-link", "sec"} {
		if k := ingEntry(t, c, name).Kind; k != ingestLink {
			t.Errorf("%s: kind %v, want a link kept as a link", name, k)
		}
	}
	if c.Incomplete {
		t.Errorf("c Incomplete = true with notes %v", c.Notes)
	}
	ln := plan.Caches[1]
	if len(ln.Entries) != 0 || !ln.Incomplete {
		t.Errorf("a staged cache that is a link: entries %v, Incomplete %v; want none, and incomplete", ingRels(ln), ln.Incomplete)
	}
}

func TestIngestSkipsNamesWithControlCharacters(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/ok", "ok")
	ingWrite(t, staging, "c/bad\nname", "x")
	ingWrite(t, staging, "c/ctl\x01x", "x")
	ingWrite(t, staging, "c/bad\xffname", "x")
	ingWrite(t, staging, "c/dir\x02/inner", "x")

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	if want := []string{"ok"}; !slices.Equal(ingRels(pc), want) {
		t.Fatalf("entries = %v, want %v", ingRels(pc), want)
	}
	if !pc.Incomplete || len(pc.Notes) != 4 {
		t.Fatalf("Incomplete = %v, notes %q; want incomplete with 4 notes", pc.Incomplete, pc.Notes)
	}
	if notes := strings.Join(pc.Notes, "\n"); strings.Contains(notes, "inner") {
		t.Errorf("notes %q name the inside of a skipped directory", notes)
	}
}

func TestIngestForcesModes(t *testing.T) {
	staging := t.TempDir()
	modes := map[string]os.FileMode{
		"c/a":       0o600,
		"c/b":       0o700,
		"c/c":       0o750,
		"c/d":       0o644,
		"c/e/f":     0o600,
		"c/e/g.exe": 0o755,
	}
	for rel, m := range modes {
		ingWrite(t, staging, rel, "x")
		if err := os.Chmod(filepath.Join(staging, filepath.FromSlash(rel)), m); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(staging, "c", "e"), 0o700); err != nil {
		t.Fatal(err)
	}
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	want := map[string]struct {
		kind ingestKind
		mode os.FileMode
	}{
		"a":       {ingestFile, 0o644},
		"b":       {ingestFile, 0o755},
		"c":       {ingestFile, 0o755},
		"d":       {ingestFile, 0o644},
		"e":       {ingestDir, 0o755},
		"e/f":     {ingestFile, 0o644},
		"e/g.exe": {ingestFile, 0o755},
	}
	for rel, w := range want {
		e := ingEntry(t, pc, rel)
		if e.Kind != w.kind || e.Mode != w.mode {
			t.Errorf("%s: kind %v mode %o, want kind %v mode %o", rel, e.Kind, e.Mode, w.kind, w.mode)
		}
	}
}

func TestIngestBoundsRefuseBeforeAnythingIsPlanned(t *testing.T) {
	staging := t.TempDir()
	for _, rel := range []string{"a/1", "a/2", "a/3"} {
		ingWrite(t, staging, rel, "0123456789")
	}
	ingWrite(t, staging, "b/1", "0123456789")
	ingWrite(t, staging, "b/2", "0123456789")
	one := ingestCache{Name: "a", StagingName: "a", PlacePath: "/p/a", Writable: true}
	two := ingestCache{Name: "b", StagingName: "b", PlacePath: "/p/b", Writable: true}

	for _, tc := range []struct {
		name   string
		caches []ingestCache
		b      ingestBounds
		want   string
	}{
		{"entries", []ingestCache{one}, ingestBounds{MaxEntries: 2}, "cache a: more than 2 entries"},
		{"bytes", []ingestCache{one}, ingestBounds{MaxBytes: 25}, "cache a: more than 25 bytes"},
		{"across caches", []ingestCache{two, one}, ingestBounds{MaxEntries: 3}, "cache a: more than 3 entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := ingPlanBounded(t, staging, tc.caches, tc.b)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if plan.Caches != nil {
				t.Errorf("a plan of %d caches came back with the error", len(plan.Caches))
			}
		})
	}
}

func TestIngestReplaceClassifies(t *testing.T) {
	for _, tc := range []struct {
		pattern, rel string
		want         bool
	}{
		{"index/**", "index", true},
		{"index/**", "index/ab/x", true},
		{"index/**", "indexes/x", false},
		{"index/**", "config.json", false},
		{"simple-v*/**", "simple-v17/a/b.html", true},
		{"simple-v*/**", "simple-v17", true},
		{"simple-v*/**", "simple", false},
		{"simple-v*/**", "other/simple-v17/x", false},
		{"_cacache/index-v5/**", "_cacache/index-v5/aa/bb", true},
		{"_cacache/index-v5/**", "_cacache/index-v5", true},
		{"_cacache/index-v5/**", "_cacache/content-v2/x", false},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/b/d/c", false},
		{"**/x", "a/b/x", true},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
	} {
		if got := replaceMatch(tc.pattern, tc.rel); got != tc.want {
			t.Errorf("replaceMatch(%q, %q) = %v, want %v", tc.pattern, tc.rel, got, tc.want)
		}
	}

	staging := t.TempDir()
	ingWrite(t, staging, "cargo/index/ab/x", "i")
	ingWrite(t, staging, "cargo/config.json", "c")
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "cargo", StagingName: "cargo", PlacePath: "/p/cargo", Replace: []string{"index/**"}, Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	for rel, want := range map[string]bool{
		"index": true, "index/ab": true, "index/ab/x": true, "config.json": false,
	} {
		if got := ingEntry(t, pc, rel).Replace; got != want {
			t.Errorf("%s: Replace = %v, want %v", rel, got, want)
		}
	}
}

func TestIngestEntriesOfATopComponentAreContiguous(t *testing.T) {
	staging := t.TempDir()
	for _, rel := range []string{"a/1", "a/2/3", "b", "c/x", "a/z"} {
		ingWrite(t, staging, rel, "x")
	}
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	prev := ""
	for _, e := range plan.Caches[0].Entries {
		top, _, _ := strings.Cut(e.Rel, "/")
		if top != prev && seen[top] {
			t.Fatalf("the entries under %s are not contiguous: %v", top, ingRels(plan.Caches[0]))
		}
		seen[top] = true
		prev = top
	}
}

func TestIngestExcludesNonWritableCaches(t *testing.T) {
	staging := t.TempDir()
	ingMkfifo(t, filepath.Join(staging, "ro", "pipe"))
	ingWrite(t, staging, "rw/x", "x")

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "ro", StagingName: "ro", PlacePath: "/p/ro", Writable: false},
		{Name: "rw", StagingName: "rw", PlacePath: "/p/rw", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Caches) != 1 || plan.Caches[0].Name != "rw" {
		t.Fatalf("planned caches %+v, want only rw", plan.Caches)
	}
}

func TestIngestPlacePathIsChecked(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/x", "x")
	for _, p := range []string{"", "relative", "/a/../b", "/a/", "/a\tb", "/a\nb"} {
		_, err := planIngest(staging, []ingestCache{{Name: "c", StagingName: "c", PlacePath: p, Writable: true}}, ingestBounds{})
		if err == nil {
			t.Errorf("place path %q accepted, want an error", p)
		}
	}
	if _, err := planIngest(staging, []ingestCache{{Name: "c", StagingName: "c", PlacePath: "/", Writable: true}}, ingestBounds{}); err != nil {
		t.Errorf("place path / refused: %v", err)
	}
}

func TestIngestMissingStagedCacheIsIncomplete(t *testing.T) {
	staging := t.TempDir()
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "gone", StagingName: "gone", PlacePath: "/p/gone", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	pc := plan.Caches[0]
	if !pc.Incomplete || len(pc.Entries) != 0 || len(pc.Notes) != 1 {
		t.Errorf("missing cache: Incomplete %v, entries %v, notes %q; want incomplete, empty, one note", pc.Incomplete, ingRels(pc), pc.Notes)
	}
}

func TestWriteIngestTarRoundTrip(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/index/x", "idx")
	ingWrite(t, staging, "c/plain", "p")
	ingWrite(t, staging, "c/sub/run.sh", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(staging, "c", "plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(staging, "c", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(staging, "c", "sub", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/fetch/staging/c/plain", filepath.Join(staging, "c", "ln")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("plain", filepath.Join(staging, "c", "rel")); err != nil {
		t.Fatal(err)
	}
	ingWrite(t, staging, "d/z", "z")
	if err := os.MkdirAll(filepath.Join(staging, "e"), 0o755); err != nil {
		t.Fatal(err)
	}

	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/home/agent/.cache/c", Replace: []string{"index/**"}, Writable: true},
		{Name: "d", StagingName: "d", PlacePath: "/home/agent/.cache/d", Writable: true},
		{Name: "e", StagingName: "e", PlacePath: "/home/agent/.cache/e", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	// Cache 0 is c: its entries in walk order, each kept or replaced as planned.
	var buf bytes.Buffer
	if err := writeIngestCacheTar(&buf, plan, 0); err != nil {
		t.Fatal(err)
	}
	got, order := ingReadTar(t, &buf)
	wantOrder := []string{"entries", "data/", "data/index/", "data/index/x", "data/ln", "data/plain", "data/rel", "data/sub/", "data/sub/run.sh", "end"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("cache 0's entries = %v, want %v", order, wantOrder)
	}
	wantFiles := map[string]string{
		"entries":         "r index\nr index/x\nk ln\nk plain\nk rel\nk sub\nk sub/run.sh\n",
		"data/index/x":    "idx",
		"data/plain":      "p",
		"data/sub/run.sh": "#!/bin/sh\n",
		"end":             "",
	}
	for name, want := range wantFiles {
		if string(got[name].data) != want {
			t.Errorf("%s = %q, want %q", name, got[name].data, want)
		}
	}
	wantHeaders := map[string]struct {
		typ  byte
		mode int64
		link string
	}{
		"data/":           {tar.TypeDir, 0o755, ""},
		"data/index/":     {tar.TypeDir, 0o755, ""},
		"data/index/x":    {tar.TypeReg, 0o644, ""},
		"data/ln":         {tar.TypeSymlink, 0o777, "/home/agent/.cache/c/plain"},
		"data/plain":      {tar.TypeReg, 0o644, ""},
		"data/rel":        {tar.TypeSymlink, 0o777, "plain"},
		"data/sub/":       {tar.TypeDir, 0o755, ""},
		"data/sub/run.sh": {tar.TypeReg, 0o755, ""},
	}
	for name, want := range wantHeaders {
		e, ok := got[name]
		if !ok {
			t.Errorf("no entry %s", name)
			continue
		}
		if e.hdr.Typeflag != want.typ || e.hdr.Mode != want.mode || e.hdr.Linkname != want.link {
			t.Errorf("%s: type %q mode %o link %q, want type %q mode %o link %q",
				name, e.hdr.Typeflag, e.hdr.Mode, e.hdr.Linkname, want.typ, want.mode, want.link)
		}
	}

	// Cache 1 is d: one kept file. Cache 2 is e: nothing staged, so no entries and
	// no data.
	buf.Reset()
	if err := writeIngestCacheTar(&buf, plan, 1); err != nil {
		t.Fatal(err)
	}
	got, order = ingReadTar(t, &buf)
	if want := []string{"entries", "data/", "data/z", "end"}; !slices.Equal(order, want) {
		t.Errorf("cache 1's entries = %v, want %v", order, want)
	}
	if e := string(got["entries"].data); e != "k z\n" {
		t.Errorf("cache 1's entries file = %q, want %q", e, "k z\n")
	}
	if e := string(got["data/z"].data); e != "z" {
		t.Errorf("cache 1's data/z = %q, want %q", e, "z")
	}
	buf.Reset()
	if err := writeIngestCacheTar(&buf, plan, 2); err != nil {
		t.Fatal(err)
	}
	got, order = ingReadTar(t, &buf)
	if want := []string{"entries", "data/", "end"}; !slices.Equal(order, want) {
		t.Errorf("cache 2's entries = %v, want %v", order, want)
	}
	if e := got["entries"].data; len(e) != 0 {
		t.Errorf("cache 2's entries file = %q, want none", e)
	}
	if err := writeIngestCacheTar(io.Discard, plan, 3); err == nil {
		t.Error("cache 3 of a 3-cache plan was written, want an error")
	}
}

// ingTarEntry is one entry of a tar stream read back: its header and content.
type ingTarEntry struct {
	hdr  *tar.Header
	data []byte
}

// ingReadTar reads a tar stream to its end: its entries by name, and their names in
// stream order. Every entry must be owned by 0:0 with no names.
func ingReadTar(t *testing.T, r io.Reader) (map[string]ingTarEntry, []string) {
	t.Helper()
	got := map[string]ingTarEntry{}
	var order []string
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: owner %d:%d %q:%q, want 0:0 with no names", h.Name, h.Uid, h.Gid, h.Uname, h.Gname)
		}
		got[h.Name] = ingTarEntry{h, data}
		order = append(order, h.Name)
	}
	return got, order
}

// TestIngestEntriesAreParentsFirstAndContiguous holds the walk to the order the
// in-place step needs at every depth: each entry's parent comes before it, and the
// entries under each directory are one run right after it.
func TestIngestEntriesAreParentsFirstAndContiguous(t *testing.T) {
	staging := t.TempDir()
	for _, rel := range []string{"a/1", "a/2/3", "a/2/4/5", "a/z", "b/x/y/z", "b.txt", "b/w", "c/x/y", "c/q"} {
		ingWrite(t, staging, "t/"+rel, "x")
	}
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "t", StagingName: "t", PlacePath: "/p/t", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	entries := plan.Caches[0].Entries
	index := map[string]int{}
	for i, e := range entries {
		index[e.Rel] = i
	}
	if len(entries) != 17 {
		t.Fatalf("%d entries, want 17: %v", len(entries), ingRels(plan.Caches[0]))
	}
	for i, e := range entries {
		if p := path.Dir(e.Rel); p != "." {
			if j, ok := index[p]; !ok || j > i {
				t.Errorf("%s comes at %d, before its parent %s", e.Rel, i, p)
			}
		}
		end := i + 1
		for end < len(entries) && strings.HasPrefix(entries[end].Rel, e.Rel+"/") {
			end++
		}
		for j := end; j < len(entries); j++ {
			if strings.HasPrefix(entries[j].Rel, e.Rel+"/") {
				t.Errorf("the entries under %s are not one run: %v", e.Rel, ingRels(plan.Caches[0]))
				break
			}
		}
	}
}

func TestWriteIngestTarRefusesAFileThatChanged(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/f", "abc")
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: "c", StagingName: "c", PlacePath: "/p/c", Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(staging, "c", "f"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("d"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var buf bytes.Buffer
	err = writeIngestCacheTar(&buf, plan, 0)
	if err == nil || !strings.Contains(err.Error(), "changed after it was planned") {
		t.Fatalf("err = %v, want a file that changed after it was planned", err)
	}
}
