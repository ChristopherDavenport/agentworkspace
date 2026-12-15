package checkout

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// landID is the place id the landing tests use.
const landID = "0123abcd"

// landPerson makes the person's repository with one commit on main, under a
// new temporary directory, and returns the repository and the directory.
func landPerson(t *testing.T, g *Git) (person, dir string) {
	t.Helper()
	dir = t.TempDir()
	person = filepath.Join(dir, "person")
	newRepo(t, g, person)
	return person, dir
}

// landClone clones the person's repository into dir/work, with an identity and
// commits signed off, and returns the clone. It stands for the place's
// repository.
func landClone(t *testing.T, g *Git, person, dir string) string {
	t.Helper()
	work := filepath.Join(dir, "work")
	gitRun(t, g, dir, "clone", "--quiet", person, work)
	gitRun(t, g, work, "config", "user.name", "Test")
	gitRun(t, g, work, "config", "user.email", "test@example.com")
	gitRun(t, g, work, "config", "commit.gpgsign", "false")
	return work
}

// landSetup is landPerson and landClone, with the start commit: the person's
// main at the start, which the place began from.
func landSetup(t *testing.T, g *Git) (person, work, start string) {
	t.Helper()
	person, dir := landPerson(t, g)
	start = gitRun(t, g, person, "rev-parse", "HEAD")
	return person, landClone(t, g, person, dir), start
}

// landBundle writes a bundle of revs, as git bundle create takes them, made in
// work, and returns its path.
func landBundle(t *testing.T, g *Git, work string, revs ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "return.bundle")
	gitRun(t, g, work, append([]string{"bundle", "create", file}, revs...)...)
	return file
}

// landRequest is the request to land bundle in person, from a place that
// started at start on main. from names the branches the work resumes.
func landRequest(t *testing.T, person, bundle, start string, from ...string) LandRequest {
	t.Helper()
	return LandRequest{
		Repo:      person,
		Bundle:    bundle,
		ID:        landID,
		StartRefs: map[string]string{"HEAD": start, "refs/heads/main": start},
		From:      from,
		Scratch:   t.TempDir(),
	}
}

// gitInput runs git with stdin in dir and returns its output, trimmed. It fails
// the test on an error.
func gitInput(t *testing.T, g *Git, dir, stdin string, args ...string) string {
	t.Helper()
	out, err := g.RunInput(context.Background(), dir, strings.NewReader(stdin), args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// landCommitFiles writes each file of files (name to content) under work and
// commits them together.
func landCommitFiles(t *testing.T, g *Git, work string, files map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		writeFile(t, filepath.Join(work, name), files[name])
		gitRun(t, g, work, "add", "--", name)
	}
	gitRun(t, g, work, "commit", "--quiet", "-m", "files")
}

// hostileBundle is a bundle of one commit, unrelated to any repository, whose
// tree holds a file config under a directory called name.
func hostileBundle(t *testing.T, g *Git, name string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")
	mkdir(t, src)
	gitRun(t, g, src, "init", "--quiet", "-b", "main")
	gitRun(t, g, src, "config", "user.name", "Test")
	gitRun(t, g, src, "config", "user.email", "test@example.com")
	blob := gitInput(t, g, src, "x", "hash-object", "-w", "--stdin")
	inner := gitInput(t, g, src, "100644 blob "+blob+"\tconfig\n", "mktree")
	outer := gitInput(t, g, src, "040000 tree "+inner+"\t"+name+"\n", "mktree")
	commitOID := gitInput(t, g, src, "", "commit-tree", outer, "-m", "hostile")
	gitRun(t, g, src, "update-ref", "refs/heads/main", commitOID)
	file := filepath.Join(t.TempDir(), "hostile.bundle")
	gitRun(t, g, src, "bundle", "create", file, "main")
	return file
}

// branchesOf lists the branch refs of the repository at repo.
func branchesOf(t *testing.T, g *Git, repo string) []string {
	t.Helper()
	return strings.Fields(gitRun(t, g, repo, "for-each-ref", "--format=%(refname)", "refs/heads/"))
}

// TestLandLandsNewCommitsOnAWorkspaceBranch is a bundle of two new commits on
// main: they land on workspace/<id>/main, the person's main does not move, and
// two commits are counted.
func TestLandLandsNewCommitsOnAWorkspaceBranch(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	commit(t, g, work, "c.txt", "c")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "main", "^"+start)
	req := landRequest(t, person, bundle, start)

	got, err := Land(context.Background(), g, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the repository to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/main"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if got.Repo.Head != head || got.Repo.Commits != 2 {
		t.Errorf("Head, Commits = %s, %d; want %s, 2", got.Repo.Head, got.Repo.Commits, head)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/"+got.Repo.Branch); at != head {
		t.Errorf("the landed branch holds %s, want %s", at, head)
	}
	if main := gitRun(t, g, person, "rev-parse", "refs/heads/main"); main != start {
		t.Errorf("the person's main moved to %s, want %s", main, start)
	}
	if len(got.Refs) != 1 || got.Refs[0].Name != "refs/heads/main" || got.Refs[0].Old != "" || got.Refs[0].New != head {
		t.Errorf("Refs = %+v, want the main head landed as new", got.Refs)
	}
	if _, err := os.Stat(filepath.Join(req.Scratch, "q.git")); !os.IsNotExist(err) {
		t.Errorf("the quarantine was kept: %v", err)
	}
	if refs := gitRun(t, g, person, "for-each-ref", "refs/workspace-landing/"); refs != "" {
		t.Errorf("temporary refs were kept: %s", refs)
	}
}

// TestLandRefusesATreeThatNamesGitsDirectory is a bundle whose tree holds a
// config under a name git means as its own directory. Land refuses it
// terminally, the bundle is kept, and the person's repository holds no new
// branch.
func TestLandRefusesATreeThatNamesGitsDirectory(t *testing.T) {
	g := testGit(t)
	for _, name := range []string{".git", ".GIT", ".git ", "git~1", ".git."} {
		t.Run(name, func(t *testing.T) {
			person, _, start := landSetup(t, g)
			bundle := hostileBundle(t, g, name)
			got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
			if err != nil {
				t.Fatal(err)
			}
			if got.Repo.Err == "" || got.Repo.Retryable {
				t.Fatalf("Err = %q, Retryable = %t; want a terminal refusal", got.Repo.Err, got.Repo.Retryable)
			}
			if got.Repo.Bundle != bundle {
				t.Errorf("Bundle = %q, want the kept bundle %q", got.Repo.Bundle, bundle)
			}
			if branches := branchesOf(t, g, person); !slices.Equal(branches, []string{"refs/heads/main"}) {
				t.Errorf("branches = %q, want only main", branches)
			}
		})
	}
}

// TestLandRefusesANewGitlink is a commit that adds a submodule pointer where
// the start had none. Land refuses the repository, and names the path.
func TestLandRefusesANewGitlink(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, work, "update-index", "--add", "--cacheinfo", "160000,"+start+",sub")
	gitRun(t, g, work, "commit", "--quiet", "-m", "submodule")
	bundle := landBundle(t, g, work, "main", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Repo.Err, `"sub"`) || got.Repo.Retryable {
		t.Fatalf("Err = %q, Retryable = %t; want a terminal refusal naming sub", got.Repo.Err, got.Repo.Retryable)
	}
	if branches := branchesOf(t, g, person); !slices.Equal(branches, []string{"refs/heads/main"}) {
		t.Errorf("branches = %q, want only main", branches)
	}
}

// TestLandSkipsAStartRefThatIsNotACommit is a start ref that names an annotated
// tag of a blob. The work adds a submodule pointer, so the landing reads the
// start's trees. The blob tag is left out of those reads, and the refusal of
// the new gitlink stays terminal and names its path.
func TestLandSkipsAStartRefThatIsNotACommit(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	blob := gitInput(t, g, person, "data\n", "hash-object", "-w", "--stdin")
	gitRun(t, g, person, "tag", "-a", "-m", "a blob", "blobtag", blob)
	tag := gitRun(t, g, person, "rev-parse", "refs/tags/blobtag")
	gitRun(t, g, work, "update-index", "--add", "--cacheinfo", "160000,"+start+",sub")
	gitRun(t, g, work, "commit", "--quiet", "-m", "submodule")
	bundle := landBundle(t, g, work, "main", "^"+start)
	req := landRequest(t, person, bundle, start)
	req.StartRefs["refs/tags/blobtag"] = tag

	got, err := Land(context.Background(), g, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Repo.Err, `"sub"`) || got.Repo.Retryable {
		t.Fatalf("Err = %q, Retryable = %t; want a terminal refusal naming sub", got.Repo.Err, got.Repo.Retryable)
	}
}

// TestLandAcceptsAMovedGitlink is a commit that moves the pointer of a submodule
// the start already had. It lands.
func TestLandAcceptsAMovedGitlink(t *testing.T) {
	g := testGit(t)
	person, dir := landPerson(t, g)
	first := gitRun(t, g, person, "rev-parse", "HEAD")
	gitRun(t, g, person, "update-index", "--add", "--cacheinfo", "160000,"+first+",sub")
	gitRun(t, g, person, "commit", "--quiet", "-m", "submodule")
	start := gitRun(t, g, person, "rev-parse", "HEAD")
	work := landClone(t, g, person, dir)
	commit(t, g, work, "b.txt", "b")
	moved := gitRun(t, g, work, "rev-parse", "HEAD")
	gitRun(t, g, work, "update-index", "--cacheinfo", "160000,"+moved+",sub")
	gitRun(t, g, work, "commit", "--quiet", "-m", "move the submodule")
	bundle := landBundle(t, g, work, "main", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the moved pointer to land", got.Repo.Err)
	}
	if got.Repo.Commits != 2 {
		t.Errorf("Commits = %d, want 2", got.Repo.Commits)
	}
}

// TestLandFastForwardsAFromBranch is a From branch the person has not moved: the
// work fast-forwards it in place, and main stays where it was.
func TestLandFastForwardsAFromBranch(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, person, "branch", "feature", start)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "feature", start)
	commit(t, g, work, "b.txt", "b")
	commit(t, g, work, "c.txt", "c")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "feature", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start, "feature"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the From branch to fast-forward", got.Repo.Err)
	}
	if got.Repo.Branch != "feature" || got.Repo.Commits != 2 {
		t.Errorf("Branch, Commits = %q, %d; want feature, 2", got.Repo.Branch, got.Repo.Commits)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/feature"); at != head {
		t.Errorf("feature holds %s, want %s", at, head)
	}
	if main := gitRun(t, g, person, "rev-parse", "refs/heads/main"); main != start {
		t.Errorf("main moved to %s, want %s", main, start)
	}
	if len(got.Refs) != 1 || got.Refs[0].Old != start || got.Refs[0].New != head {
		t.Errorf("Refs = %+v, want feature from start to head", got.Refs)
	}
}

// TestLandRefusesAFromBranchThatMoved is a From branch the person moved to a
// commit of its own after the start. The work does not fast-forward it, so Land
// refuses terminally, keeps the bundle and leaves the branch as the person left
// it.
func TestLandRefusesAFromBranchThatMoved(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, person, "branch", "feature", start)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "feature", start)
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "feature", "^"+start)
	tree := gitRun(t, g, person, "rev-parse", start+"^{tree}")
	moved := gitRun(t, g, person, "commit-tree", tree, "-p", start, "-m", "moved meanwhile")
	gitRun(t, g, person, "update-ref", "refs/heads/feature", moved, start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start, "feature"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err == "" || got.Repo.Retryable || got.Repo.Bundle != bundle {
		t.Fatalf("Err = %q, Retryable = %t, Bundle = %q; want a terminal refusal keeping the bundle", got.Repo.Err, got.Repo.Retryable, got.Repo.Bundle)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/feature"); at != moved {
		t.Errorf("feature holds %s, want the person's %s", at, moved)
	}
	if len(got.Refs) != 0 {
		t.Errorf("Refs = %+v, want none: nothing lands once a From branch is refused", got.Refs)
	}
}

// TestLandKeepsAnAgentsRefOutOfAnotherSessionsBranch is a ref the agent made as
// workspace/other/x. It lands nested under this place's id, and the person's
// workspace/other/x does not move.
func TestLandKeepsAnAgentsRefOutOfAnotherSessionsBranch(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, person, "update-ref", "refs/heads/workspace/other/x", start)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "workspace/other/x", start)
	commit(t, g, work, "b.txt", "b")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "workspace/other/x", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the ref to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/workspace/other/x"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/"+got.Repo.Branch); at != head {
		t.Errorf("the landed branch holds %s, want %s", at, head)
	}
	if other := gitRun(t, g, person, "rev-parse", "refs/heads/workspace/other/x"); other != start {
		t.Errorf("workspace/other/x moved to %s, want %s", other, start)
	}
}

// TestLandPutsACheckedOutFromBranchUnderTheId is a From branch that is checked
// out in the person's repository. The work lands under workspace/<id>/ and a
// note says so; the checked-out branch does not move.
func TestLandPutsACheckedOutFromBranchUnderTheId(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	commit(t, g, work, "c.txt", "c")
	bundle := landBundle(t, g, work, "main", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start, "main"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the work to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/main"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if main := gitRun(t, g, person, "rev-parse", "refs/heads/main"); main != start {
		t.Errorf("the checked-out main moved to %s, want %s", main, start)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, "checked out") }) {
		t.Errorf("Notes = %q, want a line saying main is checked out", got.Notes)
	}
}

// TestLandNamesASanitisedBranch is a branch whose name git takes but the landing
// charset does not. It lands under the sanitised name, and a note names the
// change.
func TestLandNamesASanitisedBranch(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "feat+x", start)
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "feat+x", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the branch to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/feat-x"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, "feat-x") }) {
		t.Errorf("Notes = %q, want a line naming the change", got.Notes)
	}
}

// TestLandNamesABranchWithAHash is a branch named issue#42, a name git takes
// that the landing charset does not. It lands as issue-42, with a note.
func TestLandNamesABranchWithAHash(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "issue#42", start)
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "issue#42", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the branch to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/issue-42"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, "issue-42") }) {
		t.Errorf("Notes = %q, want a line naming the change", got.Notes)
	}
}

// TestLandKeepsTwoNamesThatSanitiseAlike is two branches, x-y and x@y, whose
// names the landing charset makes the same. Neither refuses the repository: the
// later one takes a -2 suffix with a note, and each lands at its own head.
func TestLandKeepsTwoNamesThatSanitiseAlike(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "x-y", start)
	commit(t, g, work, "a.txt", "a")
	xy := gitRun(t, g, work, "rev-parse", "HEAD")
	gitRun(t, g, work, "checkout", "--quiet", "-b", "x@y", start)
	commit(t, g, work, "b.txt", "b")
	xaty := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "refs/heads/x-y", "refs/heads/x@y", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want both to land", got.Repo.Err)
	}
	if len(got.Refs) != 2 {
		t.Fatalf("Refs = %+v, want two landed heads", got.Refs)
	}
	heads := map[string]string{}
	for _, r := range got.Refs {
		heads[r.Name] = r.New
		if at := gitRun(t, g, person, "rev-parse", "refs/heads/"+r.Branch); at != r.New {
			t.Errorf("%s landed as %s holding %s, want %s", r.Name, r.Branch, at, r.New)
		}
	}
	if heads["refs/heads/x-y"] != xy || heads["refs/heads/x@y"] != xaty {
		t.Errorf("heads = %q, want x-y at %s and x@y at %s", heads, xy, xaty)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, "-2") }) {
		t.Errorf("Notes = %q, want a line naming the -2 suffix", got.Notes)
	}
}

// TestLandLandsADetachedHead is a detached head, held as a workspace-detached
// ref in the bundle. It lands as workspace/<id>/HEAD-<7 of its oid>.
func TestLandLandsADetachedHead(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	gitRun(t, g, work, "update-ref", "refs/workspace-detached/7", head)
	bundle := landBundle(t, g, work, "refs/workspace-detached/7", "^"+start)

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the detached head to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/HEAD-" + head[:7]; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/"+got.Repo.Branch); at != head {
		t.Errorf("the landed branch holds %s, want %s", at, head)
	}
}

// TestLandReviewsAHookManagersConfig is a commit that adds a hook manager's
// config. The repository still lands, and the review names the path.
func TestLandReviewsAHookManagersConfig(t *testing.T) {
	for _, p := range []string{".husky/pre-commit", "packages/app/.husky/pre-commit", "lefthook.yml", "tools/lefthook.yaml", ".pre-commit-config.yaml"} {
		t.Run(p, func(t *testing.T) {
			g := testGit(t)
			person, work, start := landSetup(t, g)
			landCommitFiles(t, g, work, map[string]string{p: "hook\n"})
			bundle := landBundle(t, g, work, "main", "^"+start)

			got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
			if err != nil {
				t.Fatal(err)
			}
			if got.Repo.Err != "" {
				t.Fatalf("Err = %q, want the repository to land", got.Repo.Err)
			}
			want := agentworkspace.ReviewItem{Path: p}
			if !slices.ContainsFunc(got.Review, func(r agentworkspace.ReviewItem) bool {
				return r.Path == want.Path && r.Reason != ""
			}) {
				t.Errorf("Review = %+v, want an item for %s with a reason", got.Review, p)
			}
		})
	}
}

// TestLandReviewsACommittedBareLayout is a commit that lays out a bare
// repository in a directory: HEAD with objects/ and refs/, or config beside HEAD.
// The review names the directory.
func TestLandReviewsACommittedBareLayout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{name: "HEAD with objects and refs", files: map[string]string{
			"sub/HEAD": "ref: refs/heads/main\n", "sub/objects/.keep": "", "sub/refs/.keep": "",
		}},
		{name: "config beside HEAD", files: map[string]string{
			"sub/HEAD": "ref: refs/heads/main\n", "sub/config": "[core]\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			person, work, start := landSetup(t, g)
			landCommitFiles(t, g, work, tc.files)
			bundle := landBundle(t, g, work, "main", "^"+start)

			got, err := Land(context.Background(), g, landRequest(t, person, bundle, start))
			if err != nil {
				t.Fatal(err)
			}
			if got.Repo.Err != "" {
				t.Fatalf("Err = %q, want the repository to land", got.Repo.Err)
			}
			if !slices.ContainsFunc(got.Review, func(r agentworkspace.ReviewItem) bool { return r.Path == "sub" && r.Reason != "" }) {
				t.Errorf("Review = %+v, want an item for sub", got.Review)
			}
		})
	}
}

// TestFetchBundleLandsABranch is a bundle of two commits pulled into a branch
// that does not exist yet. The branch holds the bundle's head, and no branch
// was before.
func TestFetchBundleLandsABranch(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	commit(t, g, work, "c.txt", "c")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "main", "^"+start)

	before, err := FetchBundle(context.Background(), g, person, bundle, "pulled", false)
	if err != nil {
		t.Fatal(err)
	}
	if before != "" {
		t.Errorf("before = %q, want none for a new branch", before)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/pulled"); at != head {
		t.Errorf("pulled holds %s, want %s", at, head)
	}
}

// TestFetchBundleRefusesABranchCheckedOutInAWorktree is a pull into a branch that
// a linked worktree has checked out. The pull is refused and the branch does not
// move, with or without force: force allows a non-fast-forward, not a branch a
// worktree is left behind on.
func TestFetchBundleRefusesABranchCheckedOutInAWorktree(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, person, "branch", "feature", start)
	gitRun(t, g, person, "worktree", "add", "--quiet", filepath.Join(t.TempDir(), "wt"), "feature")
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "main", "^"+start)

	for _, force := range []bool{false, true} {
		if _, err := FetchBundle(context.Background(), g, person, bundle, "feature", force); err == nil {
			t.Fatalf("FetchBundle (force %t) moved a branch checked out in a worktree", force)
		}
		if at := gitRun(t, g, person, "rev-parse", "refs/heads/feature"); at != start {
			t.Errorf("feature holds %s after force %t, want the start %s", at, force, start)
		}
	}
}

// TestFetchBundleKeepsAnotherPullsTemporaryRefs is a pull that starts while
// another pull's temporary ref sits under refs/workspace-pull/. The pull leaves
// that ref alone, and leaves none of its own behind.
func TestFetchBundleKeepsAnotherPullsTemporaryRefs(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "main", "^"+start)
	other := "refs/workspace-pull/0123456789abcdef/keep"
	gitRun(t, g, person, "update-ref", other, start)

	if _, err := FetchBundle(context.Background(), g, person, bundle, "pulled", false); err != nil {
		t.Fatal(err)
	}
	if refs := gitRun(t, g, person, "for-each-ref", "--format=%(refname)", "refs/workspace-pull/"); refs != other {
		t.Errorf("refs under refs/workspace-pull/ = %q, want only %s", refs, other)
	}
}

// TestFetchBundleRefusesATreeThatNamesGitsDirectory is a pull of a bundle whose
// tree holds a .git/config. The pull is refused and no branch is made.
func TestFetchBundleRefusesATreeThatNamesGitsDirectory(t *testing.T) {
	g := testGit(t)
	person, _, _ := landSetup(t, g)
	bundle := hostileBundle(t, g, ".git")

	if _, err := FetchBundle(context.Background(), g, person, bundle, "pulled", false); err == nil {
		t.Fatal("FetchBundle accepted a tree that names .git")
	}
	if branches := branchesOf(t, g, person); slices.Contains(branches, "refs/heads/pulled") {
		t.Errorf("branches = %q, want no pulled branch", branches)
	}
}

// TestAFailedRefCheckIsNotABadName is a name the landing checks while its
// context has ended, so git cannot run. The failure is not a name git refuses:
// the landing's failure is retryable, not a refusal of the bundle's branch.
func TestAFailedRefCheckIsNotABadName(t *testing.T) {
	g := testGit(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := &lander{ctx: ctx, g: g, req: LandRequest{Scratch: t.TempDir()}}

	if _, err := l.cleanName("refs/heads/", "main"); err == nil || isTerminal(err) {
		t.Fatalf("cleanName with a cancelled context: err = %v; want a retryable failure", err)
	}
}

// TestRefOKTakesOnlyGitsExitStatusOneAsABadName is git's check-ref-format
// answering no: exit status 1 is a bad name, and the real git says so for
// a..b. Another exit status, or a signal that kills git, is a failure the
// repository may retry, never a bad name.
func TestRefOKTakesOnlyGitsExitStatusOneAsABadName(t *testing.T) {
	g := testGit(t)
	for _, tc := range []struct {
		name string
		body string // the fake check-ref-format's shell; "" runs the real git
		ok   bool
		fail bool // the call is a retryable failure
	}{
		{name: "the real git says a..b is a bad name", ok: false},
		{name: "a passing check", body: "exit 0", ok: true},
		{name: "a bad name is exit status 1", body: "exit 1", ok: false},
		{name: "another exit status is a failure", body: "exit 128", fail: true},
		{name: "a signal that kills git is a failure", body: "kill -KILL $$", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := g
			if tc.body != "" {
				base = fakeGit(t, g, "check-ref-format", tc.body)
			}
			l := &lander{ctx: context.Background(), g: base, req: LandRequest{Scratch: t.TempDir()}}
			ok, err := l.refOK("refs/heads/a..b")
			if tc.fail {
				if err == nil || isTerminal(err) {
					t.Fatalf("refOK: ok = %t, err = %v; want a retryable failure", ok, err)
				}
				return
			}
			if err != nil || ok != tc.ok {
				t.Fatalf("refOK: ok = %t, err = %v; want ok = %t with no error", ok, err, tc.ok)
			}
		})
	}
}

// TestLandLandsAGoneFromBranchAside is a From branch the person deleted after
// the place started. The work lands under workspace/<id>/ as a new branch, a
// note says the resume branch was gone, the deleted branch is not made again,
// and nothing is refused or kept.
func TestLandLandsAGoneFromBranchAside(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	gitRun(t, g, person, "branch", "feature", start)
	gitRun(t, g, work, "checkout", "--quiet", "-b", "feature", start)
	commit(t, g, work, "b.txt", "b")
	head := gitRun(t, g, work, "rev-parse", "HEAD")
	bundle := landBundle(t, g, work, "feature", "^"+start)
	gitRun(t, g, person, "branch", "-D", "feature")

	got, err := Land(context.Background(), g, landRequest(t, person, bundle, start, "feature"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" || got.Repo.Bundle != "" {
		t.Fatalf("Err = %q, Bundle = %q; want the work to land aside with no bundle kept", got.Repo.Err, got.Repo.Bundle)
	}
	if want := "workspace/" + landID + "/feature"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if at := gitRun(t, g, person, "rev-parse", "refs/heads/"+got.Repo.Branch); at != head {
		t.Errorf("the landed branch holds %s, want %s", at, head)
	}
	if got.Repo.Commits != 1 {
		t.Errorf("Commits = %d, want 1", got.Repo.Commits)
	}
	if branches := branchesOf(t, g, person); slices.Contains(branches, "refs/heads/feature") {
		t.Errorf("branches = %q, want the deleted feature not made again", branches)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, "gone") }) {
		t.Errorf("Notes = %q, want a line saying the resume branch was gone", got.Notes)
	}
}

// TestLandRefusesATruncatedBundle is the first 100 bytes of a real bundle. In
// one cut the header is whole and only the pack is short, so unbundle fails; in
// the other the header itself is cut, so list-heads fails. Our own pack step made
// the file, so Land refuses the repository terminally and keeps the bundle, and
// the person's repository holds no new branch, whatever git's standard error says.
func TestLandRefusesATruncatedBundle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prereq bool // the bundle names the start as a prerequisite, so its header is longer than 100 bytes
	}{
		{name: "header whole, pack cut"},
		{name: "header cut", prereq: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			person, work, start := landSetup(t, g)
			commit(t, g, work, "b.txt", "b")
			revs := []string{"main"}
			if tc.prereq {
				revs = append(revs, "^"+start)
			}
			whole := landBundle(t, g, work, revs...)
			data, err := os.ReadFile(whole)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) <= 100 {
				t.Fatalf("the bundle is %d bytes, want more than 100 to cut", len(data))
			}
			truncated := filepath.Join(t.TempDir(), "truncated.bundle")
			if err := os.WriteFile(truncated, data[:100], 0o644); err != nil {
				t.Fatal(err)
			}

			got, err := Land(context.Background(), g, landRequest(t, person, truncated, start))
			if err != nil {
				t.Fatal(err)
			}
			if got.Repo.Err == "" || got.Repo.Retryable {
				t.Fatalf("Err = %q, Retryable = %t; want a terminal refusal", got.Repo.Err, got.Repo.Retryable)
			}
			if got.Repo.Bundle != truncated {
				t.Errorf("Bundle = %q, want the kept bundle %q", got.Repo.Bundle, truncated)
			}
			if branches := branchesOf(t, g, person); !slices.Equal(branches, []string{"refs/heads/main"}) {
				t.Errorf("branches = %q, want only main", branches)
			}
		})
	}
}

// fakeGit is a Git whose executable is a shell script under t.TempDir(). When
// one of the call's arguments is subcommand, the script runs body (shell); any
// other call runs the real git, base. The Git keeps base's environment.
func fakeGit(t *testing.T, base *Git, subcommand, body string) *Git {
	t.Helper()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = '" + subcommand + "' ]; then\n" + body + "\n  fi\ndone\nexec '" + base.Path + "' \"$@\"\n"
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Git{Path: path, Env: base.Env}
}

// TestLandRetriesAFullDiskInUnbundle is a sound bundle whose unbundle fails for
// want of disk space. The failure is retryable, not a refusal, so the bundle is
// not kept, and a Return with the disk freed lands it.
func TestLandRetriesAFullDiskInUnbundle(t *testing.T) {
	g := testGit(t)
	person, work, start := landSetup(t, g)
	commit(t, g, work, "b.txt", "b")
	bundle := landBundle(t, g, work, "main")

	full := fakeGit(t, g, "unbundle", "printf '%s\\n' 'fatal: write error: No space left on device' >&2\nexit 1")
	got, err := Land(context.Background(), full, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err == "" || !got.Repo.Retryable {
		t.Fatalf("Err = %q, Retryable = %t; want a retryable failure", got.Repo.Err, got.Repo.Retryable)
	}
	if got.Repo.Bundle != "" {
		t.Errorf("Bundle = %q, want no bundle kept for a retryable failure", got.Repo.Bundle)
	}
	if branches := branchesOf(t, g, person); !slices.Equal(branches, []string{"refs/heads/main"}) {
		t.Errorf("branches = %q, want only main", branches)
	}

	got, err = Land(context.Background(), g, landRequest(t, person, bundle, start))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("the retry with a free disk: Err = %q; want it to land", got.Repo.Err)
	}
}

// TestRefusesWorkClassifiesGitsStderr is the classification of a failed git
// call. The stderr that refuses the work (an object check's failure, a bundle
// git cannot read) refuses it; a full disk, a ref lock or an I/O error does not.
func TestRefusesWorkClassifiesGitsStderr(t *testing.T) {
	for _, tc := range []struct {
		stderr  string
		refusal bool
	}{
		{"error: object 2e65efe2a145dda7ee51d1741299f848e5bf752e: hasDotgit: contains '.git'", true},
		{"fatal: fsck error in packed object", true},
		{"error: object 4b825dc642cb6eb9a060e54bf8d69288fbee4904: error in object: zeroPaddedFilemode", true},
		{"error: refs/heads/x: bad object 1234", true},
		{"fatal: missing blob 0123abcd", true},
		{"fatal: missing tree 0123abcd", true},
		{"fatal: missing commit 0123abcd", true},
		{"fatal: missing tag 0123abcd", true},
		{"fatal: unable to create '/tmp/missing/x.lock': No such file or directory", false},
		{"error: cannot lock ref 'refs/heads/missing-branch': File exists", false},
		{"error: '/tmp/x.bundle' does not look like a v2 or v3 bundle file", true},
		{"error: unrecognized header: xyz", true},
		{"error: Repository lacks these prerequisite commits:", true},
		{"fatal: early EOF\nerror: index-pack died", true},
		{"fatal: write error: No space left on device", false},
		{"fatal: write error: No space left on device\nerror: index-pack died", false},
		{"error: unable to write file: No space left on device", false},
		{"error: cannot lock ref 'refs/land/heads/main': Unable to create '/r/refs/land/heads/main.lock': File exists.", false},
		{"fatal: read error: Input/output error", false},
		{"fatal: unable to create temporary file: Too many open files", false},
	} {
		t.Run(tc.stderr, func(t *testing.T) {
			if got := refusesWork(errors.New(tc.stderr)); got != tc.refusal {
				t.Errorf("refusesWork = %t, want %t", got, tc.refusal)
			}
		})
	}
}

// landCloneOf makes the clone a place starts from, with Clone itself, at the
// branch from ("" for HEAD), and points its alternates back at the host so git
// in the clone can read the objects. It returns the clone's manifest record.
func landCloneOf(t *testing.T, g *Git, person, dir, from string) ManifestRepo {
	t.Helper()
	rc, err := Clone(context.Background(), g, landID, person, filepath.Join(dir, "place", "work"), &ObjectSlots{}, from)
	if err != nil {
		t.Fatal(err)
	}
	hostAlternates(t, rc)
	gitRun(t, g, rc.Clone, "config", "commit.gpgsign", "false")
	return rc
}

// landRequestOf is the request to land bundle in person from the start that a
// clone's manifest record holds, filled as a Return fills it.
func landRequestOf(t *testing.T, person, bundle string, rc ManifestRepo) LandRequest {
	t.Helper()
	req := LandRequest{
		Repo:        person,
		Bundle:      bundle,
		ID:          landID,
		StartRefs:   rc.StartRefs,
		StartHead:   rc.StartHead,
		StartBranch: rc.StartBranch,
		Scratch:     t.TempDir(),
	}
	if rc.From != "" {
		req.From = []string{rc.From}
	}
	return req
}

// bundleOf makes a bundle in the clone of rc of revs, excluding the manifest's
// start head and every start ref's oid, as a Return makes it.
func bundleOf(t *testing.T, g *Git, rc ManifestRepo, revs ...string) string {
	t.Helper()
	args := append([]string{}, revs...)
	args = append(args, "^"+rc.StartHead)
	for _, oid := range rc.StartRefs {
		args = append(args, "^"+oid)
	}
	return landBundle(t, g, rc.Clone, args...)
}

// TestLandTakesTheStartBranchOfAClonesManifest is a place that started on main.
// Its clone commits twice on another branch and once on main, and the bundle
// names the other branch first. The landing takes main, the start branch, as
// the one the summary reports, and counts the three commits.
func TestLandTakesTheStartBranchOfAClonesManifest(t *testing.T) {
	g := testGit(t)
	person, dir := landPerson(t, g)
	start := gitRun(t, g, person, "rev-parse", "HEAD")
	rc := landCloneOf(t, g, person, dir, "")
	gitRun(t, g, rc.Clone, "checkout", "--quiet", "-b", "other", start)
	commit(t, g, rc.Clone, "o1.txt", "1")
	commit(t, g, rc.Clone, "o2.txt", "2")
	gitRun(t, g, rc.Clone, "checkout", "--quiet", "main")
	commit(t, g, rc.Clone, "m1.txt", "m")
	mainHead := gitRun(t, g, rc.Clone, "rev-parse", "HEAD")
	bundle := bundleOf(t, g, rc, "refs/heads/other", "refs/heads/main")

	got, err := Land(context.Background(), g, landRequestOf(t, person, bundle, rc))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the repository to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/main"; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if got.Repo.Head != mainHead || got.Repo.Commits != 3 {
		t.Errorf("Head, Commits = %s, %d; want %s, 3", got.Repo.Head, got.Repo.Commits, mainHead)
	}
}

// TestLandCountsFromADetachedStart is a place that started detached on a commit
// no ref names: main is one commit behind it. Its clone commits once on the
// detached head. The landing counts that one commit, so the start head is
// excluded too, not only the start refs.
func TestLandCountsFromADetachedStart(t *testing.T) {
	g := testGit(t)
	person, dir := landPerson(t, g)
	first := gitRun(t, g, person, "rev-parse", "HEAD")
	gitRun(t, g, person, "checkout", "--quiet", "--detach", first)
	commit(t, g, person, "x.txt", "x")
	start := gitRun(t, g, person, "rev-parse", "HEAD")
	rc := landCloneOf(t, g, person, dir, "")
	if rc.StartBranch != "" || rc.StartHead != start {
		t.Fatalf("StartBranch %q, StartHead %q; want detached at %s", rc.StartBranch, rc.StartHead, start)
	}
	commit(t, g, rc.Clone, "c.txt", "c")
	head := gitRun(t, g, rc.Clone, "rev-parse", "HEAD")
	gitRun(t, g, rc.Clone, "update-ref", "refs/workspace-detached/1", head)
	bundle := bundleOf(t, g, rc, "refs/workspace-detached/1")

	got, err := Land(context.Background(), g, landRequestOf(t, person, bundle, rc))
	if err != nil {
		t.Fatal(err)
	}
	if got.Repo.Err != "" {
		t.Fatalf("Err = %q, want the detached head to land", got.Repo.Err)
	}
	if want := "workspace/" + landID + "/HEAD-" + head[:7]; got.Repo.Branch != want {
		t.Errorf("Branch = %q, want %q", got.Repo.Branch, want)
	}
	if got.Repo.Head != head || got.Repo.Commits != 1 {
		t.Errorf("Head, Commits = %s, %d; want %s, 1", got.Repo.Head, got.Repo.Commits, head)
	}
}
