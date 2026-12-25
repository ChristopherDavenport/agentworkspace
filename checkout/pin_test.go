package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// pinFixture is a person's repository with a committed file, a tracked file
// with an uncommitted change and an untracked file, and the clone of it that a
// place starts from, with its alternates at the host again.
func pinFixture(t *testing.T) (g *Git, person string, rc ManifestRepo) {
	t.Helper()
	g = isolatedGit(t)
	person = filepath.Join(t.TempDir(), "app")
	newRepo(t, g, person)
	commit(t, g, person, "tracked.txt", "committed\n")
	writeFile(t, filepath.Join(person, "tracked.txt"), "uncommitted\n")
	writeFile(t, filepath.Join(person, "sub", "new.txt"), "untracked\n")
	symlink(t, "tracked.txt", filepath.Join(person, "link"))
	clone := filepath.Join(t.TempDir(), "clones", "app")
	rc, err := Clone(context.Background(), g, landID, person, clone, &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	return g, person, rc
}

func TestPinHoldsThePersonsStartContent(t *testing.T) {
	ctx := context.Background()
	g, _, rc := pinFixture(t)
	dest := pinPathOf(t.TempDir(), rc.Clone)
	if err := makePin(ctx, g, dest, rc); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(dest) != "app.git" || filepath.Base(filepath.Dir(dest)) != pinDir {
		t.Errorf("pin path = %s, want pin/app.git", dest)
	}
	tree, err := pinTree(ctx, g, dest)
	if err != nil {
		t.Fatal(err)
	}
	if tree != rc.StartTree {
		t.Errorf("pin tree = %s, want the start tree %s", tree, rc.StartTree)
	}
	tests := []struct {
		path, content, mode string
		ok                  bool
	}{
		{"tracked.txt", "uncommitted\n", "100644", true},
		{"sub/new.txt", "untracked\n", "100644", true},
		{"link", "tracked.txt", modeSymlink, true},
		{"sub", "", modeTree, true},
		{"missing.txt", "", "", false},
		{"sub/missing.txt", "", "", false},
		{"tracked.txt/inside", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			content, mode, ok, err := pinPath(ctx, g, dest, tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.ok || string(content) != tc.content || mode != tc.mode {
				t.Errorf("pinPath = %q, %q, %t; want %q, %q, %t", content, mode, ok, tc.content, tc.mode, tc.ok)
			}
		})
	}
}

func TestPinReportsAGitlinkAsOne(t *testing.T) {
	ctx := context.Background()
	g := isolatedGit(t)
	person := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, person)
	head := gitRun(t, g, person, "rev-parse", "HEAD")
	gitRun(t, g, person, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	gitRun(t, g, person, "commit", "--quiet", "-m", "link")
	rc, err := Clone(ctx, g, landID, person, filepath.Join(t.TempDir(), "app"), &ObjectSlots{}, "")
	if err != nil {
		t.Fatal(err)
	}
	dest := pinPathOf(t.TempDir(), rc.Clone)
	if err := makePin(ctx, g, dest, rc); err != nil {
		t.Fatal(err)
	}
	content, mode, ok, err := pinPath(ctx, g, dest, "sub")
	if err != nil || !ok || mode != gitlinkMode || content != nil {
		t.Errorf("pinPath(sub) = %q, %q, %t, %v; want a gitlink with no content", content, mode, ok, err)
	}
}

func TestPinIsDeterministicAndLeansOnThePersonsObjectsAlone(t *testing.T) {
	ctx := context.Background()
	g, person, rc := pinFixture(t)
	dest := pinPathOf(t.TempDir(), rc.Clone)
	if err := makePin(ctx, g, dest, rc); err != nil {
		t.Fatal(err)
	}
	alt, err := os.ReadFile(filepath.Join(dest, "objects", "info", "alternates"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(rc.Objects, "\n") + "\n"
	if string(alt) != want || !strings.Contains(want, person) {
		t.Errorf("pin alternates = %q, want the person's object directory %q", alt, want)
	}
	if strings.Contains(string(alt), rc.Clone) {
		t.Errorf("pin alternates %q name the clone", alt)
	}
	first := gitRun(t, g, dest, "rev-parse", pinRef)
	second := filepath.Join(t.TempDir(), "again.git")
	if err := makePin(ctx, g, second, rc); err != nil {
		t.Fatal(err)
	}
	if again := gitRun(t, g, second, "rev-parse", pinRef); again != first {
		t.Errorf("a second pin of the same tree is %s, want %s", again, first)
	}
}

func TestPinAnswersWithoutTheClone(t *testing.T) {
	ctx := context.Background()
	g, _, rc := pinFixture(t)
	dest := pinPathOf(t.TempDir(), rc.Clone)
	if err := makePin(ctx, g, dest, rc); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(rc.Clone); err != nil {
		t.Fatal(err)
	}
	content, _, ok, err := pinPath(ctx, g, dest, "sub/new.txt")
	if err != nil || !ok || string(content) != "untracked\n" {
		t.Errorf("pinPath after the clone is gone = %q, %t, %v", content, ok, err)
	}
}

func TestPinDoesNotFollowAChangeInTheClone(t *testing.T) {
	ctx := context.Background()
	g, _, rc := pinFixture(t)
	dest := pinPathOf(t.TempDir(), rc.Clone)
	if err := makePin(ctx, g, dest, rc); err != nil {
		t.Fatal(err)
	}
	// The clone's own objects: overwrite every loose one, as a place could.
	objects := filepath.Join(rc.Clone, ".git", "objects")
	n := 0
	err := filepath.WalkDir(objects, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(p, "info"+string(filepath.Separator)) || strings.Contains(p, "pack") {
			return err
		}
		n++
		if err := os.Chmod(p, 0o600); err != nil {
			return err
		}
		return os.WriteFile(p, []byte("forged"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("the clone holds no loose object to overwrite")
	}
	for path, want := range map[string]string{"tracked.txt": "uncommitted\n", "sub/new.txt": "untracked\n"} {
		content, _, ok, err := pinPath(ctx, g, dest, path)
		if err != nil || !ok || string(content) != want {
			t.Errorf("pinPath(%s) = %q, %t, %v; want %q", path, content, ok, err, want)
		}
	}
}

func TestMakeKeepsAPinOfEachClone(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	gitRun(t, f.g, filepath.Join(f.ws, "a"), "branch", "feature")
	writeFile(t, filepath.Join(f.ws, "b", "untracked.txt"), "mine\n")
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "feature"}}
	if _, err := f.m.Make(ctx, req); err != nil {
		t.Fatal(err)
	}
	place := onlyPlace(t, f.state)
	mf, err := ReadManifest(place)
	if err != nil {
		t.Fatal(err)
	}
	if len(mf.Repos) != 2 {
		t.Fatalf("manifest repos = %d, want 2", len(mf.Repos))
	}
	for _, r := range mf.Repos {
		resumed := filepath.Base(r.Path) == "a"
		if !r.Pin || r.PinFrom != resumed {
			t.Errorf("%s: pin %t, pin_from %t; want pin true, pin_from %t", r.Path, r.Pin, r.PinFrom, resumed)
		}
		dest := pinPathOf(place, r.Clone)
		tree, err := pinTree(ctx, f.g, dest)
		if err != nil {
			t.Fatal(err)
		}
		if tree != r.StartTree {
			t.Errorf("%s: pin tree %s, start tree %s", r.Path, tree, r.StartTree)
		}
	}
	b := mf.Repos[1]
	content, _, ok, err := pinPath(ctx, f.g, pinPathOf(place, b.Clone), "untracked.txt")
	if err != nil || !ok || string(content) != "mine\n" {
		t.Errorf("pin of b: untracked.txt = %q, %t, %v", content, ok, err)
	}
}

func TestAManifestWithoutPinMembersLoads(t *testing.T) {
	dir := t.TempDir()
	m := sampleManifest()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"pin"`) || strings.Contains(string(data), `"pin_from"`) {
		t.Fatalf("a repository without a pin writes the members: %s", data)
	}
	if err := WriteManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got.Repos {
		if r.Pin || r.PinFrom {
			t.Errorf("%s reads a pin that was never written", r.Path)
		}
	}
}

// modeTree is the mode of a directory in a tree, as git writes it.
const modeTree = "040000"

// pinPath reads the entry at path in the pin's start tree, in the pin
// repository at dest alone. ok is false when the tree has no entry there. For a
// file, content is its bytes and mode its git mode (100644 or 100755); for a
// symbolic link, content is the link's target and mode is 120000. A directory
// is mode 040000 and a gitlink 160000, each with no content: the entry is
// reported as what it is, never read as a file.
func pinPath(ctx context.Context, g *Git, dest, path string) (content []byte, mode string, ok bool, err error) {
	out, err := g.Run(ctx, dest, "ls-tree", "-z", pinRef, "--", filepath.ToSlash(path))
	if err != nil {
		return nil, "", false, fmt.Errorf("checkout: read %q from the pin: %w", path, err)
	}
	rec, _, _ := strings.Cut(string(out), "\x00")
	if rec == "" {
		return nil, "", false, nil
	}
	meta, name, found := strings.Cut(rec, "\t")
	f := strings.Fields(meta)
	if !found || len(f) != 3 || name != filepath.ToSlash(path) {
		return nil, "", false, fmt.Errorf("checkout: read %q from the pin: ls-tree gave %q", path, rec)
	}
	mode, typ, oid := f[0], f[1], f[2]
	if typ != "blob" {
		return nil, mode, true, nil
	}
	data, err := g.Run(ctx, dest, "cat-file", "blob", oid)
	if err != nil {
		return nil, "", false, errors.Join(fmt.Errorf("checkout: read %q from the pin", path), err)
	}
	return data, mode, true, nil
}
