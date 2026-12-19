package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// TestTheNameAgreesAcrossTreeRunAndReturn: the name Tree gives, the tree a Run was of and
// the tree a Return landed are one, whether or not the agent added a line to its own
// exclude file to hide a new file: the return commits by the recorded rules.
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
			case returned != named:
				// A place with recorded rules is committed by them, so the file the agent
				// hid through its own exclude file is carried back too.
				t.Errorf("the return's tree %s is not the name %s (hide=%t)", returned, named, hide)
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
	if _, err := f.m.Tree(ctx, f.srcID); !errors.Is(err, agentworkspace.ErrNoTreeName) || !strings.Contains(err.Error(), "before trees had names") {
		t.Fatalf("err = %v, want ErrNoTreeName saying the place predates tree names", err)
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
	named, st := runSh(t, env, nil, TreeScript, repo, suf(t), "", "1", "sub", old)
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
	list := func(rules string) string {
		return gitRun(t, g, repo, "ls-tree", "-r", "--name-only", nameWith(t, g, repo, rules))
	}
	if got := list(""); !strings.Contains(got, "a.tmp") || !strings.Contains(got, "b.dat") {
		t.Errorf("no recorded rules, but the place's own file hid a.tmp:\n%s", got)
	}
	if got := list("b.dat\n"); strings.Contains(got, "b.dat") || !strings.Contains(got, "a.tmp") {
		t.Errorf("the recorded rule b.dat did not apply:\n%s", got)
	}
}

// suf is a fresh suffix for a script call.
func suf(t *testing.T) string {
	t.Helper()
	s, err := treeSuffix()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// nameWith is the tree TreeScript names for repo under the recorded rules.
func nameWith(t *testing.T, g *Git, repo, rules string) string {
	t.Helper()
	out, st := runSh(t, scriptEnv(t), nil, TreeScript, repo, suf(t), rules, "0")
	if st != 0 || !strings.HasPrefix(string(out), "tree ") {
		t.Fatalf("TreeScript = %q, exit %d", out, st)
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "tree "))
}

func TestEachNamingHasScratchFilesOfItsOwn(t *testing.T) {
	a, b := suf(t), suf(t)
	if a == b || len(a) != 16 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("suffixes %q and %q", a, b)
	}
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	stale := []string{"agentworkspace-name." + a + ".index", "agentworkspace-name." + a + ".list", "agentworkspace-name." + a + ".index.lock"}
	for _, n := range stale {
		writeFile(t, filepath.Join(repo, ".git", n), "another call's")
	}
	env := scriptEnv(t)
	// A suffix that is not sixteen hex digits is refused before anything is made.
	for _, bad := range []string{"", "xyz", "0123456789abcdeg", "0123456789abcde", "../../../x0000000"} {
		if _, st := runSh(t, env, nil, TreeScript, repo, bad, "", "0"); st == 0 {
			t.Errorf("suffix %q was taken", bad)
		}
	}
	if _, st := runSh(t, env, nil, TreeScript, repo, b, "", "0"); st != 0 {
		t.Fatalf("exit %d", st)
	}
	for _, n := range stale {
		if got, err := os.ReadFile(filepath.Join(repo, ".git", n)); err != nil || string(got) != "another call's" {
			t.Errorf("%s of another call was touched: %q, %v", n, got, err)
		}
	}
	for _, n := range []string{"agentworkspace-name." + b + ".index", "agentworkspace-name." + b + ".list", "agentworkspace-name." + b + ".index.lock"} {
		if _, err := os.Lstat(filepath.Join(repo, ".git", n)); err == nil {
			t.Errorf("%s is left behind", n)
		}
	}
	// A file already at this call's name refuses the call, as does a link.
	writeFile(t, filepath.Join(repo, ".git", "agentworkspace-name."+b+".list"), "x")
	if _, st := runSh(t, env, nil, TreeScript, repo, b, "", "0"); st == 0 {
		t.Error("a list file that was already there was taken")
	}
}

func TestThePlacesConfigDoesNotBendTheName(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	commit(t, g, repo, "lf.txt", "one\ntwo\n")
	commit(t, g, repo, "keep.txt", "keep\n")
	writeFile(t, filepath.Join(repo, "keep.txt"), "edited\n")
	writeFile(t, filepath.Join(repo, "lf.txt"), "one\r\ntwo\r\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "new\n")
	want := nameWith(t, g, repo, "")
	tests := []struct {
		name  string
		setup func()
	}{
		{"core.worktree elsewhere", func() {
			other := t.TempDir()
			writeFile(t, filepath.Join(other, "README"), "elsewhere")
			gitRun(t, g, repo, "config", "core.worktree", other)
		}},
		{"core.sparseCheckout", func() {
			gitRun(t, g, repo, "config", "core.sparseCheckout", "true")
			writeFile(t, filepath.Join(repo, ".git", "info", "sparse-checkout"), "nothing\n")
		}},
		{"index.sparse", func() { gitRun(t, g, repo, "config", "index.sparse", "true") }},
		{"core.autocrlf", func() { gitRun(t, g, repo, "config", "core.autocrlf", "true") }},
		{"core.eol", func() { gitRun(t, g, repo, "config", "core.eol", "crlf") }},
		{"core.safecrlf", func() { gitRun(t, g, repo, "config", "core.safecrlf", "true") }},
		{"core.fileMode", func() { gitRun(t, g, repo, "config", "core.fileMode", "false") }},
		{"core.symlinks", func() { gitRun(t, g, repo, "config", "core.symlinks", "false") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			if got := nameWith(t, g, repo, ""); got != want {
				t.Errorf("the name is %s with %s, %s without", got, tc.name, want)
			}
		})
	}
}

func TestANameRefusesAGitThatIsNotADirectory(t *testing.T) {
	g := testGit(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "r")
	newRepo(t, g, repo)
	real := filepath.Join(dir, "real.git")
	if err := os.Rename(filepath.Join(repo, ".git"), real); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(){
		"a link": func() { symlink(t, real, filepath.Join(repo, ".git")) },
		"a file": func() { writeFile(t, filepath.Join(repo, ".git"), "gitdir: "+real+"\n") },
	} {
		t.Run(name, func(t *testing.T) {
			plant()
			defer os.Remove(filepath.Join(repo, ".git"))
			if _, st := runSh(t, scriptEnv(t), nil, TreeScript, repo, suf(t), "", "0"); st == 0 {
				t.Error("the script named a tree through a .git that is not a directory")
			}
		})
	}
}

// TestRecordedRulesAreReadAsGitReadsAnExcludeFile: each line of the table is a rule text
// and the files it must hide, over files that exist.
func TestRecordedRulesAreReadAsGitReadsAnExcludeFile(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	files := []string{"foo", "foo ", "-dash", "#hash", "!bang", "keep", "a.log", "b.tmp"}
	for _, f := range files {
		writeFile(t, filepath.Join(repo, f), f)
	}
	tests := []struct {
		name, rules string
		hidden      []string
	}{
		{"plain", "a.log\nb.tmp\n", []string{"a.log", "b.tmp"}},
		{"no newline at the end", "a.log\nb.tmp", []string{"a.log", "b.tmp"}},
		{"CRLF", "a.log\r\nb.tmp\r\n", []string{"a.log", "b.tmp"}},
		{"trailing spaces are trimmed", "a.log  \nb.tmp \n", []string{"a.log", "b.tmp"}},
		{"an escaped trailing space is kept", "foo\\ \n", []string{"foo "}},
		{"an escaped backslash does not quote the space", "foo\\\\ \n", nil},
		{"a leading dash", "-dash\n", []string{"-dash"}},
		{"a comment", "#hash\na.log\n", []string{"a.log"}},
		{"an escaped hash", "\\#hash\n", []string{"#hash"}},
		{"an escaped bang", "\\!bang\n", []string{"!bang"}},
		{"a negation", "*.log\n*.tmp\n!b.tmp\n", []string{"a.log"}},
		{"blank lines", "\n\n  \na.log\n", []string{"a.log"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listed := strings.Split(gitRun(t, g, repo, "ls-tree", "-r", "--name-only", "-z", nameWith(t, g, repo, tc.rules)), "\x00")
			var hidden []string
			for _, f := range files {
				if !slices.Contains(listed, f) {
					hidden = append(hidden, f)
				}
			}
			slices.Sort(hidden)
			want := slices.Clone(tc.hidden)
			slices.Sort(want)
			if !slices.Equal(hidden, want) {
				t.Errorf("hidden %q, want %q", hidden, want)
			}
		})
	}
}

// TestARecordedRuleOutranksATrackedGitignoreNegation: a rule the maker recorded (a mount
// point, a copied file) is not undone by a "!" in a tracked .gitignore.
func TestARecordedRuleOutranksATrackedGitignoreNegation(t *testing.T) {
	g := testGit(t)
	repo := filepath.Join(t.TempDir(), "r")
	newRepo(t, g, repo)
	commit(t, g, repo, ".gitignore", "!copied.env\n")
	writeFile(t, filepath.Join(repo, "copied.env"), "x")
	if got := gitRun(t, g, repo, "ls-tree", "-r", "--name-only", nameWith(t, g, repo, "copied.env\n")); strings.Contains(got, "copied.env") {
		t.Errorf("a tracked ! undid a recorded rule:\n%s", got)
	}
	if got := gitRun(t, g, repo, "ls-tree", "-r", "--name-only", nameWith(t, g, repo, "")); !strings.Contains(got, "copied.env") {
		t.Errorf("with no recorded rule the file is missing:\n%s", got)
	}
}

// TestAGitignoreThatUnIgnoresARecordedLineNeverReadsAsUnchanged: the start tree was made
// with git's own precedence, where the tracked .gitignore's "!" wins over the person's
// info/exclude, so the file is in it; the name uses the recorded rule, which wins, so the
// file is not, and the place never reads as its start.
func TestAGitignoreThatUnIgnoresARecordedLineNeverReadsAsUnchanged(t *testing.T) {
	f := newDeriveFixtureWith(t, func(ws string) {
		g := testGit(t)
		a := filepath.Join(ws, "a")
		commit(t, g, a, ".gitignore", "!keep.log\n")
		appendFile(t, filepath.Join(a, ".git", "info", "exclude"), "*.log\n")
		writeFile(t, filepath.Join(a, "keep.log"), "x")
	})
	a := f.repo(t, "a")
	if got := gitRun(t, f.g, a.Clone, "ls-tree", "-r", "--name-only", a.StartTree); !strings.Contains(got, "keep.log") {
		t.Fatalf("the start tree lacks keep.log, so the setup is wrong:\n%s", got)
	}
	if named := f.treeOf(t); named == a.StartTree {
		t.Error("the name equals the start tree: the recorded rule did not outrank the .gitignore")
	}
}

// TestAnAgentThatDeletesTheMakersLinesCarriesNoMountPointsOrCopiesBack: the return commits by
// the recorded rules, so a file the maker excluded (here a recorded rule) stays out even
// when the agent empties its own exclude file.
func TestAnAgentThatDeletesTheMakersLinesCarriesNoMountPointsOrCopiesBack(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	// A rule the maker recorded, as for a copied file; the file is in the place.
	text := *a.Excludes + "copied.env\n"
	mustUpdate(t, f.srcDir, func(m *Manifest) {
		for i := range m.Repos {
			if m.Repos[i].Path == a.Path {
				m.Repos[i].Excludes = &text
			}
		}
	})
	writeFile(t, filepath.Join(a.Clone, "copied.env"), "secret")
	writeFile(t, filepath.Join(a.Clone, "work.txt"), "work")
	if err := os.WriteFile(filepath.Join(a.Clone, ".git", "info", "exclude"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ret, err := f.m.Return(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	var tree string
	for _, r := range ret.Repos {
		if r.Path == "a" {
			tree = r.Tree
		}
	}
	if tree == "" {
		t.Fatalf("no tree: %+v", ret.Repos)
	}
	got := gitRun(t, f.g, a.Path, "ls-tree", "-r", "--name-only", tree)
	if strings.Contains(got, "copied.env") || !strings.Contains(got, "work.txt") {
		t.Errorf("the returned tree:\n%s", got)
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

// bigRules is an exclude file over the bound the maker records.
func bigRules() string {
	var b strings.Builder
	for b.Len() <= maxRecordedExcludes {
		b.WriteString("generated-file-pattern-that-fills-the-bound-*.tmp\n")
	}
	return b.String()
}

func TestARepositoryWithTooManyExcludeRulesHasNoTreeName(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixtureWith(t, func(ws string) {
		appendFile(t, filepath.Join(ws, "a", ".git", "info", "exclude"), bigRules())
	})
	a, b := f.repo(t, "a"), f.repo(t, "b")
	if a.Excludes != nil || b.Excludes == nil {
		t.Fatalf("excludes: a %v, b %v; want none for a alone", a.Excludes != nil, b.Excludes != nil)
	}
	if notes := strings.Join(mustManifest(t, f.srcDir).Recorded.Notes, "\n"); !strings.Contains(notes, "a has no tree name") || !strings.Contains(notes, "over the") {
		t.Errorf("the made place's notes = %q", notes)
	}
	// Tree fails whole, naming the repository.
	if _, err := f.m.Tree(ctx, f.srcID); !errors.Is(err, agentworkspace.ErrNoTreeName) || !strings.Contains(err.Error(), "a has no recorded") {
		t.Errorf("Tree err = %v, want ErrNoTreeName naming a", err)
	}
	// Run has no trees and says so; the return commits a by the place's own rules.
	res, err := f.m.Run(ctx, f.srcID, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("true")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trees) != 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "no tree name") {
		t.Errorf("trees = %v, notes = %q", res.Trees, res.Notes)
	}
	writeFile(t, filepath.Join(a.Clone, "work.txt"), "w")
	writeFile(t, filepath.Join(b.Clone, "work.txt"), "w")
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(made.Notes, "\n"); !strings.Contains(notes, "a has no tree name") || strings.Contains(notes, "b has no tree name") {
		t.Errorf("the derived place's notes = %q", made.Notes)
	}
	ret, err := f.m.Return(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ret.Repos {
		if r.Tree == "" {
			t.Errorf("%s carried no tree: %+v", r.Path, r)
		}
	}
}

func TestAReturnNamesTheMainHeadAndListsTheBranchesItDoesNotCover(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	wt := filepath.Join(filepath.Dir(a.Clone), "a-linked")
	gitRun(t, f.g, a.Clone, "worktree", "add", "-q", "-b", "other", wt)
	commit(t, f.g, wt, "linked.txt", "from the linked worktree")
	writeFile(t, filepath.Join(a.Clone, "main.txt"), "main")
	named := f.treeOf(t)
	ret, err := f.m.Return(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	var got agentworkspace.ReturnedRepo
	for _, r := range ret.Repos {
		if r.Path == "a" {
			got = r
		}
	}
	if got.Tree != named {
		t.Errorf("Tree = %s, want the main tree's name %s", got.Tree, named)
	}
	if len(got.Unnamed) != 1 || !strings.HasSuffix(got.Unnamed[0], "/other") {
		t.Errorf("Unnamed = %v, want the branch other", got.Unnamed)
	}
}
