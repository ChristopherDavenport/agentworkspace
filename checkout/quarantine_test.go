package checkout

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// intakeFixture is the person's repository, a clone standing for the place's,
// and an intake of a bundle of the clone's new work into a kept repository
// beside them.
type intakeFixture struct {
	g      *Git
	person string
	work   string
	start  string
	dir    string
	in     intake
}

func newIntakeFixture(t *testing.T) *intakeFixture {
	t.Helper()
	g := testGit(t)
	person, work, start := landSetup(t, g)
	dir := t.TempDir()
	scratch := filepath.Join(dir, "scratch")
	mkdir(t, scratch)
	objects := filepath.Join(person, ".git", "objects")
	f := &intakeFixture{g: g, person: person, work: work, start: start, dir: dir}
	f.in = intake{
		Scratch:           scratch,
		Dest:              filepath.Join(dir, "kept", "q.git"),
		DestAlternates:    []string{objects},
		ScratchAlternates: []string{objects},
		RefPrefix:         "refs/derive/",
		Starts:            []string{start},
	}
	return f
}

// bundle is a bundle of the clone's branch main past the start.
func (f *intakeFixture) bundle(t *testing.T) string {
	t.Helper()
	return landBundle(t, f.g, f.work, "main", "^"+f.start)
}

func TestTakeBundleKeepsCheckedHeads(t *testing.T) {
	f := newIntakeFixture(t)
	commit(t, f.g, f.work, "new.txt", "new")
	head := gitRun(t, f.g, f.work, "rev-parse", "HEAD")
	f.in.Bundle = f.bundle(t)

	got, err := takeBundle(context.Background(), f.g, f.in, []string{f.work})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref != "refs/derive/heads/main" || got[0].OID != head || got[0].Bundle != "refs/heads/main" {
		t.Fatalf("heads = %+v, want main at %s under refs/derive/", got, head)
	}
	if oid := gitRun(t, f.g, f.in.Dest, "rev-parse", got[0].Ref); oid != head {
		t.Errorf("Dest's %s = %s, want %s", got[0].Ref, oid, head)
	}
	if blob := gitRun(t, f.g, f.in.Dest, "show", head+":new.txt"); blob != "new" {
		t.Errorf("new.txt in Dest = %q", blob)
	}
	alt, err := os.ReadFile(filepath.Join(f.in.Dest, "objects", "info", "alternates"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(f.in.DestAlternates, "\n") + "\n"; string(alt) != want {
		t.Errorf("Dest alternates = %q, want %q", alt, want)
	}
	assertNoScratch(t, f.in.Scratch)
	// The person's repository gained nothing.
	if refs := gitRun(t, f.g, f.person, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Errorf("the person's refs = %q, want only main", refs)
	}
}

// assertNoScratch fails when scratch holds anything.
func assertNoScratch(t *testing.T, scratch string) {
	t.Helper()
	entries, err := os.ReadDir(scratch)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the scratch directory still holds %d entries", len(entries))
	}
}

func TestTakeBundleRefusesACorruptObject(t *testing.T) {
	f := newIntakeFixture(t)
	f.in.Bundle = hostileBundle(t, f.g, ".git")
	f.in.Starts = nil

	if _, err := takeBundle(context.Background(), f.g, f.in, nil); err == nil {
		t.Fatal("a tree that names .git was taken")
	}
	if _, err := os.Stat(f.in.Dest); err == nil {
		if refs := gitRun(t, f.g, f.in.Dest, "for-each-ref"); refs != "" {
			t.Errorf("Dest holds refs after a refusal: %q", refs)
		}
	}
	assertNoScratch(t, f.in.Scratch)
}

func TestTakeBundleRefusesANewGitlink(t *testing.T) {
	f := newIntakeFixture(t)
	gitRun(t, f.g, f.work, "update-index", "--add", "--cacheinfo", "160000,"+f.start+",sub")
	gitRun(t, f.g, f.work, "commit", "--quiet", "-m", "submodule")
	f.in.Bundle = f.bundle(t)

	_, err := takeBundle(context.Background(), f.g, f.in, nil)
	if err == nil || !strings.Contains(err.Error(), `"sub"`) {
		t.Fatalf("err = %v, want a refusal naming sub", err)
	}
	assertNoScratch(t, f.in.Scratch)

	// Without starts the check does not run.
	f.in.Starts = nil
	if _, err := takeBundle(context.Background(), f.g, f.in, nil); err != nil {
		t.Fatalf("without starts: %v", err)
	}
}

func TestTakeBundleNamesAHeadAsAReturnDoes(t *testing.T) {
	f := newIntakeFixture(t)
	gitRun(t, f.g, f.work, "checkout", "--quiet", "-b", "feat+x", f.start)
	commit(t, f.g, f.work, "b.txt", "b")
	f.in.Bundle = landBundle(t, f.g, f.work, "feat+x", "^"+f.start)

	got, err := takeBundle(context.Background(), f.g, f.in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Ref != "refs/derive/heads/feat-x" {
		t.Fatalf("heads = %+v, want the name sanitised to feat-x", got)
	}
}

func TestTakeBundleRefusesAnAlternateInAForbiddenDirectory(t *testing.T) {
	f := newIntakeFixture(t)
	commit(t, f.g, f.work, "new.txt", "new")
	f.in.Bundle = f.bundle(t)
	link := filepath.Join(f.dir, "link")
	symlink(t, filepath.Join(f.work, ".git", "objects"), link)
	tests := []struct {
		name string
		alt  string
	}{
		{"in the clone", filepath.Join(f.work, ".git", "objects")},
		{"under the clone", filepath.Join(f.work, "sub", "objects")},
		{"through a link", link},
		{"relative", "objects"},
		{"unclean", f.person + "/.git/../.git/objects"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, which := range []string{"dest", "scratch"} {
				in := f.in
				in.Dest = filepath.Join(t.TempDir(), "q.git")
				if which == "dest" {
					in.DestAlternates = []string{tc.alt}
				} else {
					in.ScratchAlternates = []string{tc.alt}
				}
				if _, err := takeBundle(context.Background(), f.g, in, []string{f.work}); err == nil {
					t.Errorf("%s alternate %s was accepted", which, tc.alt)
				}
				if _, err := os.Stat(in.Dest); err == nil {
					t.Errorf("Dest was made for a refused alternate")
				}
			}
		})
	}
}

func TestTakeBundleTwiceAddsRefsAndKeepsAlternates(t *testing.T) {
	f := newIntakeFixture(t)
	commit(t, f.g, f.work, "one.txt", "1")
	f.in.Bundle = f.bundle(t)
	if _, err := takeBundle(context.Background(), f.g, f.in, nil); err != nil {
		t.Fatal(err)
	}
	altFile := filepath.Join(f.in.Dest, "objects", "info", "alternates")
	before, err := os.ReadFile(altFile)
	if err != nil {
		t.Fatal(err)
	}

	gitRun(t, f.g, f.work, "checkout", "--quiet", "-b", "other", f.start)
	commit(t, f.g, f.work, "two.txt", "2")
	f.in.Bundle = landBundle(t, f.g, f.work, "other", "^"+f.start)
	f.in.RefPrefix = "refs/derive-2/"
	f.in.DestAlternates = []string{"/elsewhere/ignored"} // not written: Dest exists
	// The alternate is accepted as a path; the point is that it is not written.
	if _, err := takeBundle(context.Background(), f.g, f.in, nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(altFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("alternates changed from %q to %q", before, after)
	}
	refs := strings.Fields(gitRun(t, f.g, f.in.Dest, "for-each-ref", "--format=%(refname)"))
	want := []string{"refs/derive-2/heads/other", "refs/derive/heads/main"}
	if !slices.Equal(refs, want) {
		t.Errorf("refs = %v, want %v", refs, want)
	}
}

// TestTakeBundleRefusesADeltaAgainstWhatThePlaceDoesNotHold: a pack may hold an object
// as its difference from one it only names. A repository that borrows the person's
// objects would make it whole from one the place never had.
func TestTakeBundleRefusesADeltaAgainstWhatThePlaceDoesNotHold(t *testing.T) {
	ctx := context.Background()
	f := newIntakeFixture(t)
	var lines strings.Builder
	for i := range 500 {
		fmt.Fprintf(&lines, "%x\n", sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
	}
	hidden := filepath.Join(f.dir, "hidden")
	gitRun(t, f.g, f.dir, "clone", "--quiet", f.person, hidden)
	commit(t, f.g, hidden, "big.txt", lines.String())
	base := gitRun(t, f.g, hidden, "rev-parse", "HEAD")
	gitRun(t, f.g, f.person, "fetch", "--quiet", "--no-write-fetch-head", hidden, "HEAD")

	commit(t, f.g, f.work, "big.txt", lines.String()+"one more\n")
	head := gitRun(t, f.g, f.work, "rev-parse", "HEAD")
	gitRun(t, f.g, hidden, "fetch", "--quiet", f.work, "HEAD")
	// With --shallow the deltas are made against any excluded commit's files.
	pack, err := f.g.RunInput(ctx, hidden, strings.NewReader(head+"\n^"+f.start+"\n^"+base+"\n"), "pack-objects", "--quiet", "--revs", "--thin", "--shallow", "--stdout")
	if err != nil {
		t.Fatal(err)
	}
	if len(pack) > 2000 {
		t.Fatalf("the pack is %d bytes, so it holds the file whole", len(pack))
	}
	f.in.Bundle = filepath.Join(f.dir, "thin.bundle")
	writeFile(t, f.in.Bundle, "# v2 git bundle\n-"+f.start+"\n"+head+" refs/heads/main\n\n"+string(pack))
	if _, err := takeBundle(ctx, f.g, f.in, nil); !isTerminal(err) || !strings.Contains(err.Error(), "does not hold") {
		t.Errorf("takeBundle = %v, want the bundle refused", err)
	}
}

// TestTakeBundleCopiesWhatOnlyTheScratchRepositoryBorrows is a derived place's
// return: its bundle's prerequisite is a commit held only in the kept snapshot
// quarantine q1. The scratch repository borrows the person's objects and q1, the
// destination the person's alone, so the fetch copies the snapshot's objects in
// and the destination stands without q1.
func TestTakeBundleCopiesWhatOnlyTheScratchRepositoryBorrows(t *testing.T) {
	ctx := context.Background()
	f := newIntakeFixture(t)
	objects := filepath.Join(f.person, ".git", "objects")

	// The snapshot: a commit past the start, taken into q1.
	commit(t, f.g, f.work, "snap.txt", "snapshot")
	snap := gitRun(t, f.g, f.work, "rev-parse", "HEAD")
	q1 := filepath.Join(f.dir, "q1.git")
	snapIn := f.in
	snapIn.Bundle = f.bundle(t)
	snapIn.Dest = q1
	snapIn.RefPrefix = "refs/derive/"
	if _, err := takeBundle(ctx, f.g, snapIn, []string{f.work}); err != nil {
		t.Fatal(err)
	}

	// The derived place's work, on top of the snapshot: a thin bundle.
	commit(t, f.g, f.work, "later.txt", "later")
	later := gitRun(t, f.g, f.work, "rev-parse", "HEAD")
	b2 := landBundle(t, f.g, f.work, "main", "^"+snap)

	out := f.in
	out.Bundle = b2
	out.Dest = filepath.Join(f.dir, "returned", "q2.git")
	out.ScratchAlternates = []string{objects, filepath.Join(q1, "objects")}
	out.DestAlternates = []string{objects}
	out.RefPrefix = "refs/returned/"
	out.Starts = []string{snap}
	got, err := takeBundle(ctx, f.g, out, []string{f.work})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].OID != later {
		t.Fatalf("heads = %+v, want main at %s", got, later)
	}

	if err := os.RemoveAll(q1); err != nil {
		t.Fatal(err)
	}
	gitRun(t, f.g, out.Dest, "fsck", "--connectivity-only")
	if blob := gitRun(t, f.g, out.Dest, "show", later+":snap.txt"); blob != "snapshot" {
		t.Errorf("snap.txt in the destination = %q, want it readable without q1", blob)
	}
	alt, err := os.ReadFile(filepath.Join(out.Dest, "objects", "info", "alternates"))
	if err != nil {
		t.Fatal(err)
	}
	if string(alt) != objects+"\n" {
		t.Errorf("destination alternates = %q, want the person's objects alone", alt)
	}
}
