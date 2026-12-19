package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// treeOf is the name Tree gives repository a of the source place.
func (f *deriveFixture) treeOf(t *testing.T) string {
	t.Helper()
	trees, err := f.m.Tree(context.Background(), f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range trees {
		if r.Path == "a" {
			return r.Tree
		}
	}
	t.Fatalf("no tree for a in %+v", trees)
	return ""
}

func TestTreeNamesTheWorkByTheRecordedRules(t *testing.T) {
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	if a.Excludes == nil || !strings.Contains(*a.Excludes, "") {
		t.Fatalf("Make recorded no excludes: %+v", a.Excludes)
	}
	commit(t, f.g, a.Clone, ".gitignore", "ignored.log\n")
	base := f.treeOf(t)

	// Committing without changing a file does not change the name.
	writeFile(t, filepath.Join(a.Clone, "README"), "edited\n")
	edited := f.treeOf(t)
	if edited == base {
		t.Fatal("an edit did not change the name")
	}
	gitRun(t, f.g, a.Clone, "commit", "-qam", "edit")
	if got := f.treeOf(t); got != edited {
		t.Errorf("committing changed the name: %s, was %s", got, edited)
	}
	// An untracked file that is not ignored changes it.
	writeFile(t, filepath.Join(a.Clone, "new.txt"), "new\n")
	withNew := f.treeOf(t)
	if withNew == edited {
		t.Error("an untracked file did not change the name")
	}
	// A file a tracked .gitignore ignores does not.
	writeFile(t, filepath.Join(a.Clone, "ignored.log"), "noise\n")
	if got := f.treeOf(t); got != withNew {
		t.Errorf("an ignored file changed the name")
	}
	// An edit to the tracked .gitignore does.
	writeFile(t, filepath.Join(a.Clone, ".gitignore"), "\n")
	if got := f.treeOf(t); got == withNew {
		t.Error("an edit to .gitignore did not change the name")
	}
	// A deleted tracked file does.
	os.Remove(filepath.Join(a.Clone, "README"))
	before := f.treeOf(t)
	writeFile(t, filepath.Join(a.Clone, "README"), "edited\n")
	if f.treeOf(t) == before {
		t.Error("restoring a deleted file did not change the name")
	}
}

// TestTheNameAgreesAcrossTreeRunAndReturn: with the place's exclude file as the maker
// wrote it, the name Tree gives, the tree a Run was of and the tree a Return landed are
// one. When the agent adds a line to its own exclude file to hide a new file, Tree and
// Run still hold the file and the return's own commit, which uses the place's rules,
// does not: that difference is what this test documents.
func TestTheNameAgreesAcrossTreeRunAndReturn(t *testing.T) {
	ctx := context.Background()
	for _, hide := range []bool{false, true} {
		name := "untouched"
		if hide {
			name = "the agent hid a file"
		}
		t.Run(name, func(t *testing.T) {
			f := newDeriveFixture(t)
			a := f.repo(t, "a")
			writeFile(t, filepath.Join(a.Clone, "README"), "changed\n")
			writeFile(t, filepath.Join(a.Clone, "new.txt"), "new\n")
			if hide {
				appendFile(t, filepath.Join(a.Clone, ".git", "info", "exclude"), "hidden.txt\n")
				writeFile(t, filepath.Join(a.Clone, "hidden.txt"), "secret\n")
			}
			named := f.treeOf(t)
			res, err := f.m.Run(ctx, f.srcID, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("true")}})
			if err != nil {
				t.Fatal(err)
			}
			var ran string
			for _, r := range res.Trees {
				if r.Path == "a" {
					ran = r.Tree
				}
			}
			if ran != named {
				t.Errorf("the run's tree %q is not the name %q", ran, named)
			}
			if hide {
				if out := gitRun(t, f.g, a.Clone, "ls-tree", "-r", "--name-only", named); !strings.Contains(out, "hidden.txt") {
					t.Errorf("the named tree lacks the hidden file:\n%s", out)
				}
			}
			ret, err := f.m.Return(ctx, f.srcID)
			if err != nil {
				t.Fatal(err)
			}
			var returned string
			for _, r := range ret.Repos {
				if r.Path == "a" {
					returned = r.Tree
				}
			}
			switch {
			case returned == "":
				t.Fatalf("the return carried no tree: %+v", ret.Repos)
			case hide && returned == named:
				t.Error("the return's tree holds the hidden file: its commit should use the place's own rules")
			case !hide && returned != named:
				t.Errorf("the return's tree %s is not the name %s", returned, named)
			}
		})
	}
}

func TestTheReturnsTreeOfADerivedPlaceIsTheHeldCommitsTree(t *testing.T) {
	f := newDeriveFixture(t)
	id, out := f.deriveWork(t)
	_ = id
	var tree, head string
	for _, r := range out.Repos {
		if r.Path == "a" {
			tree, head = r.Tree, r.Head
		}
		if r.Path == "b" && r.Tree != "" {
			t.Errorf("b carried nothing and has the tree %s", r.Tree)
		}
	}
	dir := filepath.Join(filepath.Dir(f.srcDir), id)
	held := filepath.Join(dir, returnedDir, "a.git")
	if want := gitRun(t, f.g, held, "rev-parse", head+"^{tree}"); tree != want {
		t.Errorf("tree = %q, want %q", tree, want)
	}
}

func TestAPlaceMadeBeforeTreeNamesHasNoTreeButStillRuns(t *testing.T) {
	ctx := context.Background()
	f := newPlanFixture(t)
	mustUpdate(t, f.srcDir, func(m *Manifest) {
		for i := range m.Repos {
			m.Repos[i].Excludes = nil
		}
	})
	if _, err := f.m.Tree(ctx, f.srcID); !errors.Is(err, agentworkspace.ErrNotDerivable) || !strings.Contains(err.Error(), "before trees had names") {
		t.Fatalf("err = %v, want ErrNotDerivable saying the place predates tree names", err)
	}
	res, err := f.m.Run(ctx, f.srcID, runPlan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trees) != 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "no tree name") {
		t.Errorf("trees = %v, notes = %q", res.Trees, res.Notes)
	}
}

func TestTreeHasATimeout(t *testing.T) {
	f := newDeriveFixture(t)
	f.m.o.TreeTimeout = time.Nanosecond
	_, err := f.m.Tree(context.Background(), f.srcID)
	if !errors.Is(err, agentworkspace.ErrTreeTooLarge) {
		t.Fatalf("err = %v, want ErrTreeTooLarge", err)
	}
}

func TestTreeRefusesAPlaceThatIsNotRunning(t *testing.T) {
	f := newDeriveFixture(t)
	f.m.live[f.srcID].ended = true
	if _, err := f.m.Tree(context.Background(), f.srcID); !errors.Is(err, agentworkspace.ErrNotDerivable) {
		t.Fatalf("err = %v", err)
	}
}

// TestTheNamingScriptKeepsGitlinksAsTheSnapshotDoes: a tracked gitlink is set to the
// commit it started at whatever its nested repository's HEAD is now, as the snapshot
// does, and an untracked nested repository is left out.
func TestTheNamingScriptKeepsGitlinksAsTheSnapshotDoes(t *testing.T) {
	g := testGit(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "r")
	newRepo(t, g, repo)
	gitRun(t, g, repo, "config", "commit.gpgsign", "false")
	sub := filepath.Join(repo, "sub")
	newRepo(t, g, sub)
	old := gitRun(t, g, sub, "rev-parse", "HEAD")
	gitRun(t, g, repo, "update-index", "--add", "--cacheinfo", "160000,"+old+",sub")
	gitRun(t, g, repo, "commit", "-qm", "sub")
	commit(t, g, sub, "later.txt", "x") // the nested repository's HEAD moves on
	newRepo(t, g, filepath.Join(repo, "loose"))
	commit(t, g, filepath.Join(repo, "loose"), "f", "f")

	env := scriptEnv(t)
	named, st := runSh(t, env, []byte(""), TreeScript, repo, "1", "sub", old)
	if st != 0 || !strings.HasPrefix(string(named), "tree ") {
		t.Fatalf("TreeScript = %q, exit %d", named, st)
	}
	tree := strings.TrimSpace(strings.TrimPrefix(string(named), "tree "))
	if got := gitRun(t, g, repo, "ls-tree", tree, "sub"); !strings.Contains(got, old) {
		t.Errorf("sub in the named tree = %q, want the started commit %s", got, old)
	}
	if got := gitRun(t, g, repo, "ls-tree", "-r", "--name-only", tree); strings.Contains(got, "loose") {
		t.Errorf("an untracked nested repository is in the name:\n%s", got)
	}
	// The same tree the snapshot makes for it, but for the untracked nested repository
	// (which add -A takes as a gitlink).
	snap, st := runSh(t, env, nil, SnapshotScript, SnapshotArgs(CommitRepo{Dir: repo, StartTree: strings.Repeat("0", 40), StartHead: "x", Gitlinks: map[string]string{"sub": old}})...)
	if st != 0 {
		t.Fatalf("SnapshotScript exit %d", st)
	}
	f := strings.Fields(string(snap))
	snapTree := gitRun(t, g, repo, "ls-tree", f[1], "sub")
	if !strings.Contains(snapTree, old) {
		t.Errorf("the snapshot's sub = %q", snapTree)
	}
}

func TestTheNamingScriptNeverReadsThePlacesExcludeFile(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	writeFile(t, filepath.Join(repo, "a.tmp"), "x")
	writeFile(t, filepath.Join(repo, "b.dat"), "y")
	appendFile2(t, filepath.Join(repo, ".git", "info", "exclude"), "a.tmp\n")
	env := scriptEnv(t)
	run := func(rules string) string {
		out, st := runSh(t, env, []byte(rules), TreeScript, repo, "0")
		if st != 0 {
			t.Fatalf("exit %d", st)
		}
		tree := strings.TrimSpace(strings.TrimPrefix(string(out), "tree "))
		return gitRun(t, g, repo, "ls-tree", "-r", "--name-only", tree)
	}
	if got := run(""); !strings.Contains(got, "a.tmp") || !strings.Contains(got, "b.dat") {
		t.Errorf("no recorded rules, but the place's own file hid a.tmp:\n%s", got)
	}
	if got := run("b.dat\n"); strings.Contains(got, "b.dat") || !strings.Contains(got, "a.tmp") {
		t.Errorf("the recorded rule b.dat did not apply:\n%s", got)
	}
}

func appendFile2(t *testing.T, p, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	appendFile(t, p, text)
}

func TestMakeAndDeriveRecordTheExcludeTextTheyWrote(t *testing.T) {
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	disk, err := os.ReadFile(filepath.Join(a.Clone, ".git", "info", "exclude"))
	if err != nil || a.Excludes == nil || *a.Excludes != string(disk) {
		t.Fatalf("recorded %v, on disk %q, %v", a.Excludes, disk, err)
	}
	appendFile(t, filepath.Join(a.Clone, ".git", "info", "exclude"), "later\n")
	if got := f.repo(t, "a").Excludes; *got != string(disk) {
		t.Error("the recorded text follows the place's file")
	}
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	da := repoNamed(t, mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)), "a")
	if da.Excludes == nil {
		t.Error("a derived place recorded no excludes")
	}
}
