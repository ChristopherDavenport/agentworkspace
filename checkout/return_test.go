package checkout

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	f := newDockerFixture(t)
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
	if !strings.Contains(commit, " "+a.Path+" "+a.StartTree+" 0 ") || !strings.Contains(commit, " "+b.Path+" "+b.StartTree+" 0") {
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
			return killIncomplete, "checkout: processes remain after 20 passes: 77\n", true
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
