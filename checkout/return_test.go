package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// packDocker is a container.Docker that answers the commands its answer
// function claims, and gives the rest to the fake. A place keeps the docker it
// was made with, so the answer is set after Make.
type packDocker struct {
	*fakeDocker
	answer func(joined string, stdin io.Reader) (exit int, out string, ok bool)
}

// Run answers the command through answer when it claims it, recording it as a
// call, and otherwise passes it to the fake.
func (p *packDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	joined := strings.Join(args, " ")
	if p.answer != nil {
		if exit, out, ok := p.answer(joined, stdin); ok {
			p.fakeDocker.mu.Lock()
			p.calls = append(p.calls, joined)
			p.fakeDocker.mu.Unlock()
			if stdout != nil {
				io.WriteString(stdout, out)
			}
			return exit, nil
		}
	}
	return p.fakeDocker.Run(ctx, args, stdin, stdout, stderr)
}

// packFixture makes a place over the fixture's two repositories, a and b, on
// the fake docker that packDocker wraps. It returns the fixture, the docker, the
// place's directory, its live place and its manifest.
func packFixture(t *testing.T) (*dockerFixture, *packDocker, string, *livePlace, Manifest) {
	t.Helper()
	return packFixtureOver(t, "a", "b")
}

// packFixtureOver is packFixture over the two repositories named.
func packFixtureOver(t *testing.T, names ...string) (*dockerFixture, *packDocker, string, *livePlace, Manifest) {
	t.Helper()
	f := newDockerFixtureOver(t, names...)
	pd := &packDocker{fakeDocker: f.docker}
	f.m.o.Docker = pd
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	lp := f.m.live[made.ID]
	if lp == nil {
		t.Fatal("the made place is not live in the maker")
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(mf.Repos) != 2 {
		t.Fatalf("manifest repos = %d, want 2", len(mf.Repos))
	}
	return f, pd, dir, lp, mf
}

// callAt is the index of the first call from index from on that pred accepts,
// or -1.
func callAt(calls []string, from int, pred func(string) bool) int {
	for i := from; i < len(calls); i++ {
		if pred(calls[i]) {
			return i
		}
	}
	return -1
}

// The markers that tell the scripts' commands apart: each script's distinct
// text, and the repository directory a command ends with.
func isKill(c string) bool   { return strings.Contains(c, "spare=$1") }
func isCommit(c string) bool { return strings.Contains(c, "m_count=$1") }
func isRefs(dir string) func(string) bool {
	return func(c string) bool { return strings.Contains(c, "for-each-ref") && strings.HasSuffix(c, " "+dir) }
}
func isBeyond(c string) bool { return strings.Contains(c, "rev-list --count") }
func isBundle(dir string) func(string) bool {
	return func(c string) bool { return strings.Contains(c, "bundle create") && strings.HasSuffix(c, " "+dir) }
}

// answerScripts answers the four scripts of a pack for a fixture whose
// repositories a and b start at their manifest heads. a's main moved to newOID,
// and b's main is at bOID. Every bundle is bundle, and each count is 1.
func answerScripts(t *testing.T, pd *packDocker, a, b ManifestRepo, bundle string, bundleStdin *string, bOID string) {
	t.Helper()
	newOID := strings.Repeat("1", 40)
	pd.answer = func(joined string, stdin io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed " + a.Path + "\nclean " + b.Path + "\n", true
		case strings.Contains(joined, "for-each-ref") && strings.HasSuffix(joined, " "+a.Path):
			return 0, newOID + " refs/heads/main\n", true
		case strings.Contains(joined, "for-each-ref") && strings.HasSuffix(joined, " "+b.Path):
			return 0, bOID + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case strings.Contains(joined, "bundle create"):
			if bundleStdin != nil {
				data, err := io.ReadAll(stdin)
				if err != nil {
					t.Errorf("read the bundle's input: %v", err)
				}
				*bundleStdin = string(data)
			}
			return 0, bundle, true
		}
		return 0, "", false
	}
}

func TestPackRunsItsStepsInOrder(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	var stdin string
	answerScripts(t, pd, a, b, "BUNDLE OF A", &stdin, b.StartHead)

	before := len(f.docker.find(""))
	if err := f.m.pack(context.Background(), lp, dir, &mf); err != nil {
		t.Fatal(err)
	}
	calls := f.docker.find("")[before:]

	steps := []struct {
		name string
		pred func(string) bool
	}{
		{"kill", isKill},
		{"commit", isCommit},
		{"refs of a", isRefs(a.Path)},
		{"beyond", isBeyond},
		{"bundle of a", isBundle(a.Path)},
		{"refs of b", isRefs(b.Path)},
	}
	at := 0
	for _, s := range steps {
		i := callAt(calls, at, s.pred)
		if i < 0 {
			t.Fatalf("step %q does not run after the step before it; calls:\n%s", s.name, strings.Join(calls, "\n"))
		}
		at = i + 1
	}
	if n := len(f.docker.find("bundle create")); n != 1 {
		t.Errorf("bundle scripts run = %d, want 1: b did not move, so it is not bundled", n)
	}

	// The commit gets each repository's start tree, and the beyond count gets
	// the start head as its prerequisite.
	commit := calls[callAt(calls, 0, isCommit)]
	if !strings.Contains(commit, " "+a.Path+" "+a.StartTree+" "+a.StartHead+" ") || !strings.Contains(commit, " "+b.Path+" "+b.StartTree+" "+b.StartHead+" ") {
		t.Errorf("commit args do not carry each repository's start tree: %s", commit)
	}
	beyond := calls[callAt(calls, 0, isBeyond)]
	if !strings.HasSuffix(beyond, " "+a.Path+" 1 "+a.StartHead+" refs/heads/main") {
		t.Errorf("beyond args = %q, want the repository, its one start head and the moved ref", beyond)
	}
	if want := "refs/heads/main\n^" + a.StartHead + "\n"; stdin != want {
		t.Errorf("bundle input = %q, want %q", stdin, want)
	}

	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Committed != "committed" || got.Repos[1].Committed != "clean" {
		t.Errorf("committed = %q, %q; want committed, clean", got.Repos[0].Committed, got.Repos[1].Committed)
	}
	bundle := filepath.Join(dir, bundlesDir, filepath.Base(a.Clone)+".bundle")
	if got.Repos[0].Bundle != bundle {
		t.Errorf("a's bundle = %q, want %q", got.Repos[0].Bundle, bundle)
	}
	if data, err := os.ReadFile(bundle); err != nil || string(data) != "BUNDLE OF A" {
		t.Errorf("a's bundle file = %q, %v; want the bytes the script wrote", data, err)
	}
	if got.Repos[0].Landed || got.Repos[0].Err != "" {
		t.Errorf("a: landed %v, err %q; want neither", got.Repos[0].Landed, got.Repos[0].Err)
	}
	if !got.Repos[1].Landed || got.Repos[1].Bundle != "" {
		t.Errorf("b: landed %v, bundle %q; want landed with no bundle", got.Repos[1].Landed, got.Repos[1].Bundle)
	}
}

func TestPackRecordsAnOverflowAndGoesOn(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	answerScripts(t, pd, a, b, "0123456789", nil, strings.Repeat("2", 40))
	f.m.o.MaxBundle = 4
	pd.answer = withBundleFor(pd.answer, b.Path, "tiny")

	if err := f.m.pack(context.Background(), lp, dir, &mf); err != nil {
		t.Fatalf("pack returned an error for one repository's overflow: %v", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	ra := got.Repos[0]
	if ra.Err != errTooLarge.Error() || ra.Retryable || ra.Bundle != "" || ra.Landed {
		t.Errorf("a: err %q, retryable %v, bundle %q, landed %v; want the terminal overflow with no bundle", ra.Err, ra.Retryable, ra.Bundle, ra.Landed)
	}
	if _, err := os.Stat(filepath.Join(dir, bundlesDir, filepath.Base(a.Clone)+".bundle.tmp")); !os.IsNotExist(err) {
		t.Errorf("a's temporary bundle is left behind: %v", err)
	}
	rb := got.Repos[1]
	if rb.Err != "" || rb.Bundle == "" {
		t.Errorf("b: err %q, bundle %q; want b bundled and the overflow of a kept apart", rb.Err, rb.Bundle)
	}
}

// withBundleFor is answer, except that a bundle of the repository at dir writes
// out, and every other command is answered as answer does.
func withBundleFor(answer func(string, io.Reader) (int, string, bool), dir, out string) func(string, io.Reader) (int, string, bool) {
	return func(joined string, stdin io.Reader) (int, string, bool) {
		if isBundle(dir)(joined) {
			return 0, out, true
		}
		return answer(joined, stdin)
	}
}

func TestPackSkipsWhatAnEarlierPackBundled(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)
	if err := f.m.pack(context.Background(), lp, dir, &mf); err != nil {
		t.Fatal(err)
	}

	again, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.docker.find(""))
	if err := f.m.pack(context.Background(), lp, dir, &again); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.docker.find("")[before:] {
		if !isKill(c) {
			t.Errorf("a second pack ran %q; only the kill may run again", c)
		}
	}
}

func TestPackStopsWhenTheKillCannotFinish(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return killIncomplete, "checkout: processes remain after 100 passes: 77\n", true
		}
		return 0, "", false
	}
	err := f.m.pack(context.Background(), lp, dir, &mf)
	if !errors.Is(err, ErrKillIncomplete) {
		t.Fatalf("pack error = %v, want ErrKillIncomplete", err)
	}
	if n := len(f.docker.find("m_count=$1")); n != 0 {
		t.Errorf("the commit ran %d times after an unfinished kill", n)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Committed != "" || got.Repos[1].Committed != "" {
		t.Errorf("committed recorded after an unfinished kill: %q, %q", got.Repos[0].Committed, got.Repos[1].Committed)
	}
}

// TestBundledLeavesOutOnlyWhatAPackStillHas: a repository read-only, landed, or
// refused for good needs no pack, and one whose error a retry may get past, or
// that has none, does.
func TestBundledLeavesOutOnlyWhatAPackStillHas(t *testing.T) {
	tests := []struct {
		name string
		mr   ManifestRepo
		want bool
	}{
		{"nothing yet", ManifestRepo{}, false},
		{"a retryable error", ManifestRepo{Err: "disk", Retryable: true}, false},
		{"a terminal error with no bundle", ManifestRepo{Err: errTooLarge.Error()}, true},
		{"a terminal error with a bundle", ManifestRepo{Err: "refused", Bundle: "/nonexistent.bundle"}, true},
		{"landed", ManifestRepo{Landed: true}, true},
		{"read only", ManifestRepo{ReadOnly: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bundled(tt.mr); got != tt.want {
				t.Fatalf("bundled = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPackDoesNotRepackATerminalRepo refuses a's pack for good on an earlier
// return, with no bundle kept. A pack that runs again does not list its refs
// or bundle it: a retry would refuse the same way.
func TestPackDoesNotRepackATerminalRepo(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	refused := errTooLarge.Error()
	if err := UpdateManifest(dir, func(d *Manifest) { d.Repos[0].Err = refused }); err != nil {
		t.Fatal(err)
	}
	mf.Repos[0].Err = refused
	answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)

	before := len(f.docker.find(""))
	if err := f.m.pack(context.Background(), lp, dir, &mf); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.docker.find("")[before:] {
		if isRefs(a.Path)(c) || isBundle(a.Path)(c) {
			t.Errorf("a pack ran %q for a repository refused for good", c)
		}
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Err != refused || got.Repos[0].Bundle != "" {
		t.Errorf("a: err %q, bundle %q; want the refusal kept and no bundle", got.Repos[0].Err, got.Repos[0].Bundle)
	}
}

// TestReturnLeavesAnUnchangedOddRefAlone: the person's old branch with a name
// validRef refuses was in the start refs, and it has not moved. The return drops
// no name, so the repository is clean and its clone goes.
func TestReturnLeavesAnUnchangedOddRefAlone(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	odd := "refs/heads/a b"
	if err := UpdateManifest(dir, func(d *Manifest) {
		if d.Repos[0].StartRefs == nil {
			d.Repos[0].StartRefs = map[string]string{}
		}
		d.Repos[0].StartRefs[odd] = a.StartHead
	}); err != nil {
		t.Fatal(err)
	}
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n" + a.StartHead + " " + odd + "\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		}
		return 0, "", false
	}

	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	for _, n := range out.Notes {
		if strings.Contains(n, "dropped") {
			t.Errorf("a note says a ref was dropped: %q", n)
		}
	}
	if _, err := os.Stat(a.Clone); !os.IsNotExist(err) {
		t.Errorf("a's clone is kept for an unchanged odd ref: %v", err)
	}
}

// killsRun is how many kill scripts the place's docker has been asked to run.
func killsRun(f *dockerFixture) int {
	n := 0
	for _, c := range f.docker.find("") {
		if isKill(c) {
			n++
		}
	}
	return n
}

// TestEveryReturnStopsThePlaceFirst has every repository landed and committed
// already, so a return has nothing left to pack. It still stops the place's
// processes first, and the place ends.
func TestEveryReturnStopsThePlaceFirst(t *testing.T) {
	f, pd, dir, _, _ := packFixture(t)
	id := filepath.Base(dir)
	if err := UpdateManifest(dir, func(d *Manifest) {
		for i := range d.Repos {
			d.Repos[i].Landed, d.Repos[i].Committed = true, "clean"
		}
	}); err != nil {
		t.Fatal(err)
	}
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if isKill(joined) {
			return 0, "", true
		}
		return 0, "", false
	}
	if _, err := f.m.Return(context.Background(), id); err != nil {
		t.Fatalf("Return: %v", err)
	}
	if n := killsRun(f); n != 1 {
		t.Fatalf("kills = %d, want 1: a return with nothing to pack still stops the place", n)
	}
}

// TestAFailedReturnStopsThePlaceAgainAndTakesNoFetch fails b's ref listing on
// the first return, which is retryable, so the place is kept. The manifest then
// says a return has begun, and a Fetch is refused. The second return stops the
// place again, and finishes.
func TestAFailedReturnStopsThePlaceAgainAndTakesNoFetch(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	bReady := false
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\ntree " + a.StartTree + " " + a.Path + "\nclean " + b.Path + "\ntree " + b.StartTree + " " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			if !bReady {
				return 1, "", true
			}
			return 0, b.StartHead + " refs/heads/main\n", true
		}
		return 0, "", false
	}

	ctx := context.Background()
	if _, err := f.m.Return(ctx, id); err == nil || !strings.Contains(err.Error(), "can be returned again") {
		t.Fatalf("first return error = %v, want the retryable error", err)
	}
	if n := killsRun(f); n != 1 {
		t.Fatalf("kills after the first return = %d, want 1", n)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Returning {
		t.Error("the manifest does not say a return has begun")
	}
	if _, err := f.m.Fetch(ctx, id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"}); err == nil || !strings.Contains(err.Error(), "is being returned") {
		t.Fatalf("Fetch after a failed return = %v, want it refused as being returned", err)
	}

	bReady = true
	if _, err := f.m.Return(ctx, id); err != nil {
		t.Fatalf("second return: %v", err)
	}
	if n := killsRun(f); n != 2 {
		t.Fatalf("kills after the second return = %d, want 2: the second return stops the place again", n)
	}
}

func TestPlaceRefusesAnIDThatIsNotTwelveHex(t *testing.T) {
	f := newDockerFixture(t)
	for _, id := range []string{"", "../x", "ABCDEF123456", "0123456789a", "0123456789abc", "0123456789ab/"} {
		if _, _, err := f.m.place(context.Background(), id); err == nil || !strings.Contains(err.Error(), "twelve") {
			t.Errorf("place(%q) error = %v, want the id refused", id, err)
		}
	}
}

// TestReturnLandsWhatItCanAndKeepsTheRest makes a place over a and b. The
// agent commits in a, so a's bundle is real and lands. b's refs cannot be read
// on the first return, which is retryable: that return lands a, keeps the place
// and its container, and names b. The second return finds b unmoved, and ends
// the place.
func TestReturnLandsWhatItCanAndKeepsTheRest(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	g := f.g
	hostAlternates(t, a)
	gitRun(t, g, a.Clone, "config", "commit.gpgsign", "false")
	commit(t, g, a.Clone, "agent.txt", "the agent's work\n")
	newA := gitRun(t, g, a.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, g, a, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}

	bReady := false
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, newA + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			if !bReady {
				return 1, "", true
			}
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, string(bundleBytes), true
		}
		return 0, "", false
	}

	ctx := context.Background()
	out, err := f.m.Return(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "can be returned again") || !strings.Contains(err.Error(), " b") {
		t.Fatalf("first return error = %v, want the retryable error naming b", err)
	}
	if len(out.Repos) != 2 || out.Repos[0].Err != "" || out.Repos[1].Err == "" || !out.Repos[1].Retryable {
		t.Errorf("first return repos = %+v; want a landed and b retryable", out.Repos)
	}
	if n := len(f.docker.find("rm -f -v")); n != 0 {
		t.Errorf("the container was closed by a return that must be tried again (%d closes)", n)
	}
	if f.m.live[id] == nil {
		t.Error("the place is not held for the next return")
	}
	if got := gitRun(t, g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); got != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, got, newA)
	}
	if got := gitRun(t, g, a.Path, "rev-parse", "main"); got != a.StartHead {
		t.Errorf("main moved to %s, want its start %s", got, a.StartHead)
	}

	bReady = true
	out, err = f.m.Return(ctx, id)
	if err != nil {
		t.Fatalf("second return: %v", err)
	}
	for _, rr := range out.Repos {
		if rr.Err != "" {
			t.Errorf("second return: %s has error %q", rr.Path, rr.Err)
		}
	}
	if n := len(f.docker.find("rm -f -v")); n != 1 {
		t.Errorf("container closes = %d, want one", n)
	}
	if f.m.live[id] != nil {
		t.Error("the finished place is still held")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the place's state directory is kept after a finished return: %v", err)
	}
	for _, r := range []ManifestRepo{a, b} {
		if pins := gitRun(t, g, r.Path, "for-each-ref", "refs/workspace-pin/"); pins != "" {
			t.Errorf("pins left in %s: %s", r.Path, pins)
		}
	}
}

// TestAnEarlierLandingIsReportedAgain makes a return land a, whose two commits
// give the review a hook manager's config, and then fail on b, which is
// retryable. The second return finds a landed, and reports a's branch, head,
// commits and review item as the first return did.
func TestAnEarlierLandingIsReportedAgain(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	g := f.g
	hostAlternates(t, a)
	gitRun(t, g, a.Clone, "config", "commit.gpgsign", "false")
	commit(t, g, a.Clone, "agent.txt", "the agent's work\n")
	commit(t, g, a.Clone, "lefthook.yml", "pre-commit:\n  commands: {}\n")
	newA := gitRun(t, g, a.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, g, a, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}

	bReady := false
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, newA + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			if !bReady {
				return 1, "", true
			}
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "2 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, string(bundleBytes), true
		}
		return 0, "", false
	}

	ctx := context.Background()
	first, err := f.m.Return(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "can be returned again") {
		t.Fatalf("first return error = %v, want the retryable error naming b", err)
	}
	if ra := first.Repos[0]; ra.Head != newA || ra.Branch == "" || ra.Commits != 2 || len(first.Review) != 1 {
		t.Fatalf("first return: a = %+v, review = %+v; want a landed at %s with 2 commits and one review item", ra, first.Review, newA)
	}

	bReady = true
	second, err := f.m.Return(ctx, id)
	if err != nil {
		t.Fatalf("second return: %v", err)
	}
	if got, want := second.Repos[0], first.Repos[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("second return reports a as %+v, want what the first return reported: %+v", got, want)
	}
	if !slices.Equal(second.Review, first.Review) {
		t.Errorf("second return review = %+v, want the first return's %+v", second.Review, first.Review)
	}
}

// TestALandedReviewIsRelativeToTheLocation makes a nested repository sub, under
// the location, land a commit of a hook manager's config. Its review item names
// sub/lefthook.yml, in the return and in the manifest, not lefthook.yml, which
// is relative to the repository.
func TestALandedReviewIsRelativeToTheLocation(t *testing.T) {
	f, pd, dir, _, mf := packFixtureOver(t, "b", "sub")
	var sub, b ManifestRepo
	for _, r := range mf.Repos {
		if filepath.Base(r.Path) == "sub" {
			sub = r
		} else {
			b = r
		}
	}
	id := filepath.Base(dir)
	g := f.g
	hostAlternates(t, sub)
	gitRun(t, g, sub.Clone, "config", "commit.gpgsign", "false")
	commit(t, g, sub.Clone, "agent.txt", "the agent's work\n")
	commit(t, g, sub.Clone, "lefthook.yml", "pre-commit:\n  commands: {}\n")
	newSub := gitRun(t, g, sub.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, g, sub, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}

	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + sub.Path + "\nclean " + b.Path + "\n", true
		case isRefs(sub.Path)(joined):
			return 0, newSub + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 1, "", true
		case isBeyond(joined):
			if strings.Contains(joined, sub.Path) {
				return 0, "2 refs/heads/main\n", true
			}
			return 0, "0 refs/heads/main\n", true
		case isBundle(sub.Path)(joined):
			return 0, string(bundleBytes), true
		}
		return 0, "", false
	}

	// b's list fails, so the return is retryable and keeps the manifest, which
	// holds sub's landed review.
	const want = "sub/lefthook.yml"
	got, err := f.m.Return(context.Background(), id)
	if err == nil {
		t.Fatal("return: want the retryable error for b")
	}
	if !slices.ContainsFunc(got.Review, func(r agentworkspace.ReviewItem) bool { return r.Path == want && r.Reason != "" }) {
		t.Errorf("return review = %+v, want an item for %s", got.Review, want)
	}
	stored, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range stored.Repos {
		if r.Path != sub.Path {
			continue
		}
		if !slices.ContainsFunc(r.LandedReview, func(item agentworkspace.ReviewItem) bool { return item.Path == want }) {
			t.Errorf("the manifest's landed review = %+v, want an item for %s", r.LandedReview, want)
		}
	}
}

func TestValidRefAcceptsOnlyTheNamesAReturnCarries(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"refs/heads/main", true},
		{"refs/heads/feature/x-1.2_3", true},
		{"refs/heads/issue#42", true},
		{"refs/heads/feat+x", true},
		{"refs/heads/a@b", true},
		{"refs/heads/\u00fc", true},
		{"refs/heads/a-x", true},
		{"refs/heads/a/x-", true},
		{"refs/heads/a.locked", true},
		{"refs/heads/@", true},
		{"refs/workspace-detached/0", true},
		{"refs/workspace-detached/12", true},
		{"refs/heads/../../x", false},
		{"refs/heads/a.lock/b", false},
		{"refs/heads/a//b", false},
		{"refs/heads/a/", false},
		{"refs/heads/a/.hidden", false},
		{"refs/heads/.a", false},
		{"refs/heads/-x", false},
		{"refs/heads/-", false},
		{"refs/heads/feature/-x", false},
		{"refs/heads/a/-b/c", false},
		{"refs/heads/a.", false},
		{"refs/heads/a.lock", false},
		{"refs/heads/a@{b", false},
		{"refs/heads/a~b", false},
		{"refs/heads/a^b", false},
		{"refs/heads/a:b", false},
		{"refs/heads/a?b", false},
		{"refs/heads/a*b", false},
		{"refs/heads/a[b", false},
		{"refs/heads/a\\b", false},
		{"refs/heads/", false},
		{"refs/heads/a b", false},
		{"refs/heads/a\x01b", false},
		{"refs/heads/a\x7fb", false},
		{"refs/heads/a\nb", false},
		{"refs/tags/x", false},
		{"refs/workspace-detached/x", false},
		{"refs/workspace-detached/", false},
		{"refs/workspace-detached/1.0", false},
		{"refs/heads/" + strings.Repeat("a", 255-len("refs/heads/")), true},
		{"refs/heads/" + strings.Repeat("a", 256-len("refs/heads/")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validRef(tt.name); got != tt.want {
				t.Fatalf("validRef(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestTimedOutNamesOnlyAStepThatRanOut(t *testing.T) {
	past := func(parent context.Context) context.Context {
		ctx, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	live, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	callerEnded := past(context.Background())
	ended, stop := context.WithCancel(context.Background())
	stop()
	tests := []struct {
		name      string
		ctx, step context.Context
		timeout   bool
	}{
		{"a step past its own deadline", live, past(live), true},
		{"a step still running", live, live, false},
		{"the caller's deadline ended as well", callerEnded, past(callerEnded), false},
		{"the caller cancelled", ended, ended, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := timedOut(tt.ctx, tt.step, "the test step", time.Minute)
			if (err != nil) != tt.timeout {
				t.Fatalf("timedOut = %v, want a timeout %v", err, tt.timeout)
			}
			if err != nil && !strings.Contains(err.Error(), "the test step timed out after 1m0s") {
				t.Fatalf("timedOut = %q, want it to name the step and the limit", err)
			}
		})
	}
}

// TestReturnDropsABadRefAndKeepsTheCloneOfAMissingCommitLine has the refs script
// print a ref whose name holds "..", and the commit script name an unknown
// directory and omit a's line. a's commit state is then unparsed, so its clone
// is kept, and the bad ref is dropped with a note.
func TestReturnDropsABadRefAndKeepsTheCloneOfAMissingCommitLine(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed /elsewhere/unknown\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n" + strings.Repeat("3", 40) + " refs/heads/../../x\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}

	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	dropped := false
	for _, n := range out.Notes {
		dropped = dropped || (strings.Contains(n, "refs/heads/../../x") && strings.Contains(n, "dropped"))
	}
	if !dropped {
		t.Errorf("notes = %q, want a note that refs/heads/../../x was dropped", out.Notes)
	}
	if _, err := os.Stat(a.Clone); err != nil {
		t.Errorf("a's clone is gone although its commit state is unparsed: %v", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Committed != unparsedCommit {
		t.Errorf("a's committed = %q, want %q", got.Repos[0].Committed, unparsedCommit)
	}
}

// TestReturnReportsAFailedCommit has the commit script fail one repository, with
// nothing else moved. The return reports the failure as that repository's error,
// without retry, and keeps its clone. The other repository is clean and goes.
func TestReturnReportsAFailedCommit(t *testing.T) {
	tests := []struct {
		name       string
		commit     func(a, b ManifestRepo) string
		failed     int
		clean      int
		wantReason string
	}{
		{
			name:       "a's commit failed",
			commit:     func(a, b ManifestRepo) string { return "failed " + a.Path + ": disk full\nclean " + b.Path + "\n" },
			failed:     0,
			clean:      1,
			wantReason: "disk full",
		},
		{
			name:       "b's commit failed",
			commit:     func(a, b ManifestRepo) string { return "clean " + a.Path + "\nfailed " + b.Path + ": disk full\n" },
			failed:     1,
			clean:      0,
			wantReason: "disk full",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, pd, dir, _, mf := packFixture(t)
			a, b := mf.Repos[0], mf.Repos[1]
			id := filepath.Base(dir)
			pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
				switch {
				case isKill(joined):
					return 0, "", true
				case isCommit(joined):
					return 4, tt.commit(a, b), true
				case isRefs(a.Path)(joined):
					return 0, a.StartHead + " refs/heads/main\n", true
				case isRefs(b.Path)(joined):
					return 0, b.StartHead + " refs/heads/main\n", true
				case isBeyond(joined):
					return 0, "0 refs/heads/main\n", true
				}
				return 0, "", false
			}

			overlay := filepath.Join(dir, overlaysDir, "upper")
			if err := os.MkdirAll(overlay, 0o700); err != nil {
				t.Fatal(err)
			}
			out, err := f.m.Return(context.Background(), id)
			if err != nil {
				t.Fatalf("Return: %v", err)
			}
			failed, clean := mf.Repos[tt.failed], mf.Repos[tt.clean]
			rr := out.Repos[tt.failed]
			if want := "commit failed: " + tt.wantReason; rr.Err != want {
				t.Errorf("%s: err = %q, want %q", failed.Path, rr.Err, want)
			}
			if rr.Retryable {
				t.Errorf("%s: retryable, want a failed commit not to be", failed.Path)
			}
			if _, err := os.Stat(failed.Clone); err != nil {
				t.Errorf("%s: its clone is gone after a failed commit: %v", failed.Path, err)
			}
			if _, err := os.Stat(clean.Clone); !os.IsNotExist(err) {
				t.Errorf("%s: its clone is kept, want it removed as clean: %v", clean.Path, err)
			}
			if _, err := os.Stat(overlay); err != nil {
				t.Errorf("the overlays are gone although %s's commit failed: %v", failed.Path, err)
			}
			if !slices.ContainsFunc(out.Notes, func(n string) bool { return strings.Contains(n, "overlays") && strings.Contains(n, "kept") }) {
				t.Errorf("notes = %q, want a line saying the overlays were kept", out.Notes)
			}
		})
	}
}

// TestCommitRetriesAFailedRepoOnce has the commit script exit 4 on its first run,
// with a's line failed, as git gives when it cannot start a child under a full
// pids limit. a alone is run once more. When that run commits it, a is no
// failure; when that run fails it too, the second failure is a's error, and the
// first is not reported.
func TestCommitRetriesAFailedRepoOnce(t *testing.T) {
	tests := []struct {
		name    string
		second  func(a ManifestRepo) (int, string)
		wantErr string
	}{
		{
			name:   "the second run commits it",
			second: func(a ManifestRepo) (int, string) { return 0, "committed " + a.Path + "\n" },
		},
		{
			name:    "the second run fails it too",
			second:  func(a ManifestRepo) (int, string) { return 4, "failed " + a.Path + ": disk full\n" },
			wantErr: "commit failed: disk full",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, pd, dir, _, mf := packFixture(t)
			a, b := mf.Repos[0], mf.Repos[1]
			id := filepath.Base(dir)
			runs := 0
			pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
				switch {
				case isKill(joined):
					return 0, "", true
				case isCommit(joined):
					runs++
					if runs == 1 {
						return 4, "failed " + a.Path + ": git could not start a thread\nclean " + b.Path + "\n", true
					}
					status, out := tt.second(a)
					return status, out, true
				case isRefs(a.Path)(joined):
					return 0, a.StartHead + " refs/heads/main\n", true
				case isRefs(b.Path)(joined):
					return 0, b.StartHead + " refs/heads/main\n", true
				case isBeyond(joined):
					return 0, "0 refs/heads/main\n", true
				}
				return 0, "", false
			}

			out, err := f.m.Return(context.Background(), id)
			if err != nil {
				t.Fatalf("Return: %v", err)
			}
			if runs != 2 {
				t.Fatalf("commit runs = %d, want 2: the first run and one retry of a", runs)
			}
			got := out.Repos[0].Err
			if got != tt.wantErr {
				t.Errorf("a's err = %q, want %q", got, tt.wantErr)
			}
			if strings.Contains(got, "git could not start a thread") {
				t.Errorf("a's err = %q names the first failure, which the retry replaced", got)
			}
		})
	}
}

// TestCommitRetryThatCannotFinishLeavesItsReposUncommitted has the commit script
// exit 4 on its first run, with a failed and b clean, and then the retry of a
// exit 2, which is a run that did not finish. The return is an error that says
// the script exited 2 and can be tried again. a is recorded neither failed nor
// committed and records no pin of its own (the start pin Make set stays), so the
// next return runs it again. b keeps the clean its first run gave it.
func TestCommitRetryThatCannotFinishLeavesItsReposUncommitted(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	pinsBefore := slices.Clone(a.Pins)
	runs := 0
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			runs++
			if runs == 1 {
				return 4, "failed " + a.Path + ": git could not start a thread\nclean " + b.Path + "\n", true
			}
			return 2, "", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}

	_, err := f.m.Return(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "the commit script exited 2") || !strings.Contains(err.Error(), "the return can be tried again") {
		t.Fatalf("Return error = %v, want the error for a commit run that did not finish", err)
	}
	if runs != 2 {
		t.Fatalf("commit runs = %d, want 2: the first run and the retry of a", runs)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ra := got.Repos[0]; ra.Committed != "" || ra.Err != "" || ra.Retryable || !slices.Equal(ra.Pins, pinsBefore) {
		t.Errorf("a: committed %q, err %q, retryable %v, pins %v; want none recorded and pins as they were (%v)", ra.Committed, ra.Err, ra.Retryable, ra.Pins, pinsBefore)
	}
	if got.Repos[1].Committed != "clean" {
		t.Errorf("b committed = %q, want clean, the first run's result", got.Repos[1].Committed)
	}
}

// TestReturnKeepsOverlaysWhenAPackIsRefusedForGood has a's bundle pass MaxBundle,
// so a is refused for good with no bundle, and its overlay holds the work. The
// clone and the overlays stay, and the return is not retryable.
func TestReturnKeepsOverlaysWhenAPackIsRefusedForGood(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	f.m.o.MaxBundle = 4
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, strings.Repeat("1", 40) + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, "0123456789", true
		}
		return 0, "", false
	}
	overlay := filepath.Join(dir, overlaysDir, "upper")
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}

	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	ra := out.Repos[0]
	if ra.Err != errTooLarge.Error() || ra.Retryable {
		t.Errorf("a: err %q, retryable %v; want the terminal overflow", ra.Err, ra.Retryable)
	}
	if _, err := os.Stat(a.Clone); err != nil {
		t.Errorf("a's clone is gone although its pack failed: %v", err)
	}
	if _, err := os.Stat(overlay); err != nil {
		t.Errorf("the overlays are gone although a's work is in no bundle: %v", err)
	}
}

// packAnswers answers a pack's scripts for a place whose a's main is moved and
// whose b did not move, with a's bundle as bundle. Each count is 1.
func packAnswers(a, b ManifestRepo, moved, bundle string) func(string, io.Reader) (int, string, bool) {
	return func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, moved + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, bundle, true
		}
		return 0, "", false
	}
}

// TestAKeptPlaceIsMarkedEnded has a return refuse a's bundle for good, which
// keeps a's clone and the state directory, and marks the manifest ended. An
// abandon that keeps a saved bundle marks its place ended and abandoned.
func TestAKeptPlaceIsMarkedEnded(t *testing.T) {
	ctx := context.Background()
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	f.m.o.MaxBundle = 4
	pd.answer = packAnswers(a, b, strings.Repeat("1", 40), "0123456789")
	if _, err := f.m.Return(ctx, filepath.Base(dir)); err != nil {
		t.Fatalf("Return: %v", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatalf("the kept state directory has no readable manifest: %v", err)
	}
	if !got.Ended || got.Abandoned {
		t.Errorf("after a kept return: ended %v, abandoned %v; want ended and not abandoned", got.Ended, got.Abandoned)
	}

	f2, pd2, dir2, _, mf2 := packFixture(t)
	pd2.answer = packAnswers(mf2.Repos[0], mf2.Repos[1], strings.Repeat("1", 40), "0123456789")
	if _, err := f2.m.Abandon(ctx, filepath.Base(dir2)); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	got2, err := ReadManifest(dir2)
	if err != nil {
		t.Fatalf("the kept state directory has no readable manifest: %v", err)
	}
	if !got2.Ended || !got2.Abandoned {
		t.Errorf("after a kept abandon: ended %v, abandoned %v; want both", got2.Ended, got2.Abandoned)
	}
}

// TestReturnKeepsTheCloneOfARefListThatDoesNotFit has a's ref script print its
// list cut at the output limit, so the branches past the cut are not in it. The
// list is not retryable: a is refused for good with no bundle, its clone and its
// overlays are kept, and nothing is packed short.
func TestReturnKeepsTheCloneOfARefListThatDoesNotFit(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n[output cut at 1048512 bytes]\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}
	overlay := filepath.Join(dir, overlaysDir, "upper")
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}

	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	ra := out.Repos[0]
	if !strings.Contains(ra.Err, "do not fit in 1048576 bytes") || ra.Retryable || ra.Bundle != "" {
		t.Errorf("a = %+v; want the refs that do not fit, not retryable, no bundle", ra)
	}
	if ra.Clone != a.Clone {
		t.Errorf("a names clone %q, want %q kept", ra.Clone, a.Clone)
	}
	if _, err := os.Stat(a.Clone); err != nil {
		t.Errorf("a's clone is gone although its refs were not packed: %v", err)
	}
	if _, err := os.Stat(overlay); err != nil {
		t.Errorf("the overlays are gone although a's work is in no bundle: %v", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ra := got.Repos[0]; ra.Landed || ra.Bundle != "" || ra.Retryable || ra.Err == "" {
		t.Errorf("a's manifest entry = %+v; want refused for good with no bundle", ra)
	}
}

// TestReturnNamesNoCloneThatCleanupRemoves has a's landing refuse its bundle for
// good, since the bundle is not one. The bundle is kept and a's clone is not:
// its commit and refs are sound, so cleanup removes it. The result names the
// bundle and no clone.
func TestReturnNamesNoCloneThatCleanupRemoves(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	answerScripts(t, pd, a, b, "BUNDLE OF A", nil, b.StartHead)

	out, err := f.m.Return(context.Background(), id)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	ra := out.Repos[0]
	if ra.Err == "" || ra.Retryable || ra.Bundle == "" {
		t.Fatalf("a = %+v, want a refused landing that keeps its bundle", ra)
	}
	if _, err := os.Stat(a.Clone); !os.IsNotExist(err) {
		t.Fatalf("a's clone is kept, so this test does not reach the case it names: %v", err)
	}
	if ra.Clone != "" {
		t.Errorf("a names the clone %q, which the return removed", ra.Clone)
	}
}

// TestCommitScriptThatDidNotFinishRecordsNothing has the commit script die with
// status 137, as an out-of-memory kill would. The return is retryable, records no
// commit state, and closes nothing. A second return runs the commit again and
// records what it finds.
func TestCommitScriptThatDidNotFinishRecordsNothing(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	exit := 137
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			if exit == 137 {
				return 137, "", true
			}
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}

	_, err := f.m.Return(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "exited 137") || !strings.Contains(err.Error(), "the return can be tried again") {
		t.Fatalf("first return error = %v, want the retryable error for status 137", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Committed != "" || got.Repos[1].Committed != "" {
		t.Errorf("committed recorded by a commit that did not finish: %q, %q", got.Repos[0].Committed, got.Repos[1].Committed)
	}
	if n := len(f.docker.find("rm -f -v")); n != 0 {
		t.Errorf("the container was closed by a return that must be tried again (%d closes)", n)
	}

	exit = 0
	if _, err := f.m.Return(context.Background(), id); err != nil {
		t.Fatalf("second return: %v", err)
	}
	if n := len(f.docker.find("m_count=$1")); n != 2 {
		t.Errorf("commit runs = %d, want the second return to run it again (2 in all)", n)
	}
}

// TestCommitOutputThatWasCutRecordsNothing has the commit script exit 0 with a
// cut output: its lines past the cut are not in it, so the return is an error
// that records no commit state, closes nothing, and a second return, with the
// output whole, runs the commit again and records what it finds.
func TestCommitOutputThatWasCutRecordsNothing(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	cut := true
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			if cut {
				return 0, "clean " + a.Path + "\n[output cut at 1048512 bytes]\n", true
			}
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "0 refs/heads/main\n", true
		}
		return 0, "", false
	}

	_, err := f.m.Return(context.Background(), id)
	if err == nil || !errors.Is(err, errOutputCut) || !strings.Contains(err.Error(), "the return can be tried again") {
		t.Fatalf("first return error = %v, want the retryable error for a cut commit output", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Committed != "" || got.Repos[1].Committed != "" {
		t.Errorf("committed recorded from a cut commit output: %q, %q", got.Repos[0].Committed, got.Repos[1].Committed)
	}
	if n := len(f.docker.find("rm -f -v")); n != 0 {
		t.Errorf("the container was closed by a return that must be tried again (%d closes)", n)
	}

	cut = false
	if _, err := f.m.Return(context.Background(), id); err != nil {
		t.Fatalf("second return: %v", err)
	}
	if n := len(f.docker.find("m_count=$1")); n != 2 {
		t.Errorf("commit runs = %d, want the second return to run it again (2 in all)", n)
	}
}

// TestPackCarriesEveryBranchNameGitTakes moves a's branches under names git
// takes but the landing charset does not. The bundle must name each of them, and
// none is dropped.
func TestPackCarriesEveryBranchNameGitTakes(t *testing.T) {
	f, pd, dir, lp, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	names := []string{"refs/heads/issue#42", "refs/heads/feat+x", "refs/heads/a@b", "refs/heads/\u00fc"}
	newOID := strings.Repeat("1", 40)
	var stdin string
	pd.answer = func(joined string, in io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "committed " + a.Path + "\nclean " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			out := newOID + " refs/heads/main\n"
			for _, n := range names {
				out += newOID + " " + n + "\n"
			}
			return 0, out, true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			out := ""
			for _, n := range append([]string{"refs/heads/main"}, names...) {
				out += "1 " + n + "\n"
			}
			return 0, out, true
		case isBundle(a.Path)(joined):
			data, err := io.ReadAll(in)
			if err != nil {
				t.Errorf("read the bundle's input: %v", err)
			}
			stdin = string(data)
			return 0, "BUNDLE OF A", true
		}
		return 0, "", false
	}
	if err := f.m.pack(context.Background(), lp, dir, &mf); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !strings.Contains(stdin, n+"\n") {
			t.Errorf("the bundle does not carry %s; its input is:\n%s", n, stdin)
		}
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Repos[0].DroppedRefs) != 0 || got.Repos[0].Bundle == "" {
		t.Errorf("a: dropped %q, bundle %q; want nothing dropped and a bundle", got.Repos[0].DroppedRefs, got.Repos[0].Bundle)
	}
}

// TestReturnDropsARefTheNamesRefuseAndKeepsItsClone moves a ref whose name holds
// a space or a control byte, which git's ref rules refuse. The ref is dropped,
// its note is said on every return, and a keeps its clone: the dropped ref
// lives only there.
func TestReturnDropsARefTheNamesRefuseAndKeepsItsClone(t *testing.T) {
	for _, bad := range []string{"refs/heads/a b", "refs/heads/a\x01b"} {
		t.Run(fmt.Sprintf("%q", bad), func(t *testing.T) {
			f, pd, dir, _, mf := packFixture(t)
			a, b := mf.Repos[0], mf.Repos[1]
			id := filepath.Base(dir)
			pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
				switch {
				case isKill(joined):
					return 0, "", true
				case isCommit(joined):
					return 0, "clean " + a.Path + "\nclean " + b.Path + "\n", true
				case isRefs(a.Path)(joined):
					return 0, a.StartHead + " refs/heads/main\n" + strings.Repeat("3", 40) + " " + bad + "\n", true
				case isRefs(b.Path)(joined):
					return 0, b.StartHead + " refs/heads/main\n", true
				case isBeyond(joined):
					return 0, "0 refs/heads/main\n", true
				}
				return 0, "", false
			}

			out, err := f.m.Return(context.Background(), id)
			if err != nil {
				t.Fatalf("Return: %v", err)
			}
			quoted := fmt.Sprintf("%q", bad)
			noted := false
			for _, n := range out.Notes {
				noted = noted || (strings.Contains(n, quoted) && strings.Contains(n, "dropped"))
			}
			if !noted {
				t.Errorf("notes = %q, want a note that %s was dropped", out.Notes, quoted)
			}
			if _, err := os.Stat(a.Clone); err != nil {
				t.Errorf("a's clone is gone although a ref was dropped: %v", err)
			}
			got, err := ReadManifest(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Repos[0].DroppedRefs) != 1 || got.Repos[0].DroppedRefs[0] != bad {
				t.Errorf("a's dropped refs = %q, want [%q]", got.Repos[0].DroppedRefs, bad)
			}
		})
	}
}

// unchangedAnswers answers a pack for a place whose a and b are both as they
// started: the commit step finds them clean and no ref moved.
func unchangedAnswers(a, b ManifestRepo) func(string, io.Reader) (int, string, bool) {
	return func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\ntree " + a.StartTree + " " + a.Path + "\nclean " + b.Path + "\ntree " + b.StartTree + " " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, a.StartHead + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		}
		return 0, "", false
	}
}

// TestAReturnWithNothingNewNamesTheStartTree has a return find both repositories
// as they started: each names its start tree, the tree a plan run over the
// unchanged place records (a clean snapshot is the start tree).
func TestAReturnWithNothingNewNamesTheStartTree(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	pd.answer = unchangedAnswers(a, b)
	out, err := f.m.Return(context.Background(), filepath.Base(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Repos) != 2 {
		t.Fatalf("repos = %+v", out.Repos)
	}
	for i, r := range []ManifestRepo{a, b} {
		if r.StartTree == "" || out.Repos[i].Tree != r.StartTree {
			t.Errorf("%s: Tree = %q, want the start tree %q", r.Path, out.Repos[i].Tree, r.StartTree)
		}
	}
}

// TestAReturnWithWorkKeepsTheLandedTreeAndALeftAloneRepoNamesItsStart has a's work
// land, so a names the landed commit's tree as before, while b, with nothing new,
// names its start tree.
func TestAReturnWithWorkKeepsTheLandedTreeAndALeftAloneRepoNamesItsStart(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	g := f.g
	hostAlternates(t, a)
	gitRun(t, g, a.Clone, "config", "commit.gpgsign", "false")
	commit(t, g, a.Clone, "agent.txt", "the agent's work\n")
	newA := gitRun(t, g, a.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, g, a, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		switch {
		case isKill(joined):
			return 0, "", true
		case isCommit(joined):
			return 0, "clean " + a.Path + "\nclean " + b.Path + "\ntree " + b.StartTree + " " + b.Path + "\n", true
		case isRefs(a.Path)(joined):
			return 0, newA + " refs/heads/main\n", true
		case isRefs(b.Path)(joined):
			return 0, b.StartHead + " refs/heads/main\n", true
		case isBeyond(joined):
			return 0, "1 refs/heads/main\n", true
		case isBundle(a.Path)(joined):
			return 0, string(bundleBytes), true
		}
		return 0, "", false
	}
	out, err := f.m.Return(context.Background(), filepath.Base(dir))
	if err != nil {
		t.Fatal(err)
	}
	wantA := gitRun(t, g, a.Path, "rev-parse", "workspace/"+filepath.Base(dir)+"/main^{tree}")
	if out.Repos[0].Tree != wantA || wantA == a.StartTree {
		t.Errorf("a: Tree = %q, want the landed commit's tree %q (not the start tree %q)", out.Repos[0].Tree, wantA, a.StartTree)
	}
	if out.Repos[1].Tree != b.StartTree || b.StartTree == "" {
		t.Errorf("b: Tree = %q, want the start tree %q", out.Repos[1].Tree, b.StartTree)
	}
}

// TestUnchangedTreeNamesTheCleanTreeTheCommitStepGaveAndNothingElse is the cases
// of unchangedTree: the tree the commit step gave for a clean main worktree is the
// name whether the files are the start tree (a place that began with uncommitted
// changes included) or were brought back to HEAD's tree, and Tree is empty for an
// rw place, a derived one, a read-only repository, one with no tree recorded (a
// manifest written before the field), no recorded excludes, or any work.
func TestUnchangedTreeNamesTheCleanTreeTheCommitStepGaveAndNothingElse(t *testing.T) {
	f, _, _, _, mf := packFixture(t)
	mr := mf.Repos[0]
	mr.Committed, mr.Landed = "clean", true
	other := strings.Repeat("e", len(mr.StartHead))
	mr.CleanTree = other
	if got := unchangedTree(mf, mr); got != other {
		t.Fatalf("a clean tree that is not the start tree (dirty start, reverted to HEAD): %q, want %q", got, other)
	}
	mr.CleanTree = mr.StartTree
	if got := unchangedTree(mf, mr); got != mr.StartTree || got == "" {
		t.Fatalf("the start tree: %q, want %q", got, mr.StartTree)
	}
	_ = f
	cases := map[string]func(*Manifest, *ManifestRepo){
		"rw":                func(m *Manifest, _ *ManifestRepo) { m.Mode = rwModeName },
		"derived":           func(m *Manifest, _ *ManifestRepo) { m.DerivedFrom = "abcdefabcdef" },
		"read-only":         func(_ *Manifest, r *ManifestRepo) { r.ReadOnly = true },
		"an older manifest": func(_ *Manifest, r *ManifestRepo) { r.CleanTree = "" },
		"a bad tree":        func(_ *Manifest, r *ManifestRepo) { r.CleanTree = "not a tree" },
		"no excludes":       func(_ *Manifest, r *ManifestRepo) { r.Excludes = nil },
		"committed":         func(_ *Manifest, r *ManifestRepo) { r.Committed = "committed" },
		"a bundle":          func(_ *Manifest, r *ManifestRepo) { r.Bundle = "/x" },
		"left (rw)":         func(_ *Manifest, r *ManifestRepo) { r.Committed = "left" },
		"landed work":       func(_ *Manifest, r *ManifestRepo) { r.LandedHead = r.StartHead },
		"held work":         func(_ *Manifest, r *ManifestRepo) { r.Returned = []HeldHead{{Ref: "refs/heads/x", OID: r.StartHead}} },
		"not landed":        func(_ *Manifest, r *ManifestRepo) { r.Landed = false },
		"landing error":     func(_ *Manifest, r *ManifestRepo) { r.Err = "boom" },
	}
	for name, change := range cases {
		m, r := mf, mr
		change(&m, &r)
		if got := unchangedTree(m, r); got != "" {
			t.Errorf("%s: Tree = %q, want none", name, got)
		}
	}
}
