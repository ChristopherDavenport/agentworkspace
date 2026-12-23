package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// deriveWork derives a place from the fixture's source, has the "agent" commit
// agent.txt in the derived clone of a, returns the derived place, and returns its
// id and the result.
func (f *deriveFixture) deriveWork(t *testing.T) (string, agentworkspace.Returned) {
	t.Helper()
	ctx := context.Background()
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	da := repoNamed(t, mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)), "a")
	inHost(t, da, func() { commit(t, f.g, da.Clone, "agent.txt", "the agent's work\n") })
	out, err := f.m.Return(ctx, made.ID)
	if err != nil {
		t.Fatal(err)
	}
	return made.ID, out
}

// withoutPins is state without the refs that pin what the place id borrows.
func withoutPins(state, id string) string {
	var out []string
	for _, line := range strings.Split(state, "\n") {
		if !strings.Contains(line, "refs/workspace-pin/"+id+"/") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// personState is the person's repository as a return must leave it: its refs and
// every file in its object store.
func personState(t *testing.T, g *Git, repo string) string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join(repo, ".git", "objects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return gitRun(t, g, repo, "for-each-ref") + "\n" + strings.Join(files, "\n")
}

func TestReturnOfADerivedPlaceHoldsItsWorkAndWritesNothingToThePerson(t *testing.T) {
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	before := personState(t, f.g, a.Path)
	id, out := f.deriveWork(t)
	// Its own pins are all it wrote there: the held work borrows what they keep.
	if gitRun(t, f.g, a.Path, "for-each-ref", "refs/workspace-pin/"+id+"/") == "" {
		t.Error("the place holding work has no pin in the person's repository")
	}
	if after := withoutPins(personState(t, f.g, a.Path), id); after != before {
		t.Errorf("the person's repository changed:\nbefore %s\nafter  %s", before, after)
	}
	var got agentworkspace.ReturnedRepo
	for _, r := range out.Repos {
		if r.Path == "a" {
			got = r
		}
		if r.Path == "b" && r.Held {
			t.Error("b has no work and is reported held")
		}
	}
	if !got.Held || got.Branch != "" || got.Err != "" || got.Head == "" {
		t.Errorf("a's result = %+v, want held work with no landed branch", got)
	}
	if !strings.Contains(strings.Join(out.Notes, "\n"), "held for Bring") {
		t.Errorf("notes = %q, want the held heads named", out.Notes)
	}

	dir := filepath.Join(filepath.Dir(f.srcDir), id)
	mf := mustManifest(t, dir)
	da := repoNamed(t, mf, "a")
	if !mf.Ended || len(da.Returned) != 1 || da.Returned[0].OID != got.Head {
		t.Fatalf("manifest after the return: ended %t, returned %+v, head %s", mf.Ended, da.Returned, got.Head)
	}
	if _, err := os.Stat(filepath.Join(dir, quarantineDir)); err == nil {
		t.Error("the kept quarantine is still there")
	}
	if _, err := os.Stat(da.Clone); err == nil {
		t.Error("the clone is still there")
	}
	held := filepath.Join(dir, returnedDir, "a.git")
	if oid := gitRun(t, f.g, held, "rev-parse", da.Returned[0].Ref); oid != got.Head {
		t.Errorf("held head = %s, want %s", oid, got.Head)
	}
	alt, err := os.ReadFile(filepath.Join(held, "objects", "info", "alternates"))
	if err != nil || strings.TrimSpace(string(alt)) != strings.Join(da.Objects, "\n") {
		t.Errorf("held repository alternates = %q, %v; want the person's objects alone", alt, err)
	}
	// Its objects stand without the quarantine: the snapshot is in there too.
	gitRun(t, f.g, held, "fsck", "--connectivity-only")
	if f.m.live[id] != nil {
		t.Error("the returned place is still held by the maker")
	}
}

func TestReturnOfADerivedPlaceWithNoWorkHoldsNothing(t *testing.T) {
	f := newDeriveFixture(t)
	f.work(t)
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.m.Return(context.Background(), made.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range out.Repos {
		if r.Held {
			t.Errorf("%s is held with no work done in the derived place", r.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.srcDir), made.ID)); err == nil {
		t.Error("a derived place with nothing to hold left its directory")
	}
}

func TestBringPutsTheWorkInARunningPlace(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, out := f.deriveWork(t)
	var head string
	for _, r := range out.Repos {
		if r.Path == "a" {
			head = r.Head
		}
	}
	gitRun(t, f.g, a.Clone, "gc", "--prune=now", "--quiet")

	brought, err := f.m.Bring(ctx, f.srcID, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(brought.Repos) != 1 || brought.Repos[0].Path != "a" || len(brought.Repos[0].Refs) != 1 {
		t.Fatalf("brought = %+v", brought)
	}
	ref := brought.Repos[0].Refs[0]
	if want := "refs/heads/brought/" + id + "/derived"; ref.Name != want || ref.OID != head {
		t.Errorf("brought ref = %+v, want %s at %s", ref, want, head)
	}
	if oid := gitRun(t, f.g, a.Clone, "rev-parse", ref.Name); oid != ref.OID {
		t.Errorf("the place's %s = %s, the host listed %s", ref.Name, oid, ref.OID)
	}
	gitRun(t, f.g, a.Clone, "merge", "--no-edit", "--quiet", ref.Name)
	if got, err := os.ReadFile(filepath.Join(a.Clone, "agent.txt")); err != nil || string(got) != "the agent's work\n" {
		t.Errorf("after the merge agent.txt = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(a.Clone, ".git", "workspace-in")); len(entries) != 0 {
		t.Errorf("the bundle file is still in the place: %d entries", len(entries))
	}
	// The place is over: its directory is gone, and a second bring is refused.
	if _, err := os.Stat(f.childDir(id)); err == nil {
		t.Error("the brought place's directory is still there")
	}
	if _, err := f.m.Bring(ctx, f.srcID, id); !errors.Is(err, agentworkspace.ErrPlaceGone) || !strings.Contains(err.Error(), "its work was brought") {
		t.Errorf("second bring: %v", err)
	}
	// Brought round-trips through JSON.
	data, err := json.Marshal(brought)
	if err != nil {
		t.Fatal(err)
	}
	var back agentworkspace.Brought
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, brought) {
		t.Errorf("round trip = %+v, %v", back, err)
	}
}

func TestBringRefusals(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	live, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		into, from   string
		mutate, undo func()
		want         string
	}{
		{"itself", id, id, nil, nil, "itself"},
		{"not a place id", "nope", id, nil, nil, "twelve"},
		{"from is running", f.srcID, live.ID, nil, nil, "not a returned derived place"},
		{"from is no derived place", f.srcID, f.srcID, nil, nil, "itself"},
		{"into is rw", f.srcID, id, func() {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Mode = rwModeName })
		}, func() { mustUpdate(t, f.srcDir, func(m *Manifest) { m.Mode = "" }) }, "rw mode"},
		{"into is returning", f.srcID, id, func() {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Returning = true })
		}, func() { mustUpdate(t, f.srcDir, func(m *Manifest) { m.Returning = false }) }, "being returned"},
		{"into lacks the repository", f.srcID, id, func() {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Repos[0].Clone = "" })
		}, func() {}, "holds no repository"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "into lacks the repository" {
				saved := mustManifest(t, f.srcDir)
				t.Cleanup(func() { mustUpdate(t, f.srcDir, func(m *Manifest) { *m = saved }) })
			}
			if tc.mutate != nil {
				tc.mutate()
				defer tc.undo()
			}
			_, err := f.m.Bring(ctx, tc.into, tc.from)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

func TestBringRefusesAPlaceThatHoldsNoWork(t *testing.T) {
	f := newDeriveFixture(t)
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Return(context.Background(), made.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Bring(context.Background(), f.srcID, made.ID); err == nil {
		t.Error("Bring of a place with no held work succeeded")
	}
}

// TestBringWritesNothingThroughWhatThePlacePutAtTheTarget makes the bundle's
// directory a link, a FIFO and a plain file in the place: each is refused, none
// is followed or waited on.
func TestBringWritesNothingThroughWhatThePlacePutAtTheTarget(t *testing.T) {
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	id, _ := f.deriveWork(t)
	in := filepath.Join(a.Clone, ".git", "workspace-in")
	outside := t.TempDir()
	for name, plant := range map[string]func(){
		"link": func() { symlink(t, outside, in) },
		"fifo": func() {
			if err := syscall.Mkfifo(in, 0o600); err != nil {
				t.Skipf("no FIFOs: %v", err)
			}
		},
		"file": func() { writeFile(t, in, "in the way") },
	} {
		t.Run(name, func(t *testing.T) {
			os.Remove(in)
			plant()
			defer os.Remove(in)
			done := make2(func() error { _, err := f.m.Bring(context.Background(), f.srcID, id); return err })
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "not a directory") {
					t.Fatalf("err = %v, want a refusal", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("Bring hung")
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 0 {
				t.Errorf("something was written through the link: %d entries", len(entries))
			}
		})
	}
}

// make2 runs fn on its own goroutine and gives its error on the returned channel.
func make2(fn func() error) <-chan error {
	c := make(chan error, 1)
	go func() { c <- fn() }()
	return c
}

func TestAbandoningADerivedPlaceThatWasReturnedDropsItsWork(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	out, err := f.m.Abandon(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(out.Notes, "\n"), "not brought") {
		t.Errorf("notes = %q, want the dropped work named", out.Notes)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.srcDir), id)); err == nil {
		t.Error("the place's directory is still there")
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 1 || kids[0].Reason != "returned work dropped" {
		t.Errorf("Derived after the drop = %+v, %v", kids, err)
	}
	if pins := gitRun(t, f.g, f.repo(t, "a").Path, "for-each-ref", "refs/workspace-pin/"+id+"/"); pins != "" {
		t.Errorf("the dropped place's pins are left: %s", pins)
	}
}

func TestEndingTheSourceKeepsWhatWasHeld(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	out, err := f.m.Abandon(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(out.Notes, "\n"); strings.Contains(notes, id) || strings.Contains(notes, "not brought") {
		t.Errorf("the source's abandon speaks of the held work:\n%s", notes)
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateHeld || len(kids[0].Held) != 1 {
		t.Errorf("Derived of the ended source = %+v, %v; want the held place", kids, err)
	}
}

// TestAReturnWhoseBundleIsRefusedHoldsNothing is a derived place whose agent left a
// commit with a tree that names git's own directory. The return keeps the bundle,
// as a landing does, holds nothing, and writes nothing to the person's repository.
func TestAReturnWhoseBundleIsRefusedHoldsNothing(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	before := personState(t, f.g, a.Path)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(f.srcDir), made.ID)
	da := repoNamed(t, mustManifest(t, dir), "a")
	inHost(t, da, func() {
		blob := gitInput(t, f.g, da.Clone, "x", "hash-object", "-w", "--stdin")
		inner := gitInput(t, f.g, da.Clone, "100644 blob "+blob+"\tconfig\n", "mktree")
		outer := gitInput(t, f.g, da.Clone, "040000 tree "+inner+"\t.git\n", "mktree")
		hostile := gitInput(t, f.g, da.Clone, "", "commit-tree", outer, "-p", "HEAD", "-m", "hostile")
		gitRun(t, f.g, da.Clone, "update-ref", "refs/heads/derived", hostile)
	})
	out, err := f.m.Return(ctx, made.ID)
	if err != nil {
		t.Fatalf("Return: %v", err)
	}
	var got agentworkspace.ReturnedRepo
	for _, r := range out.Repos {
		if r.Path == "a" {
			got = r
		}
	}
	if got.Err == "" || got.Retryable || got.Held || got.Bundle == "" {
		t.Errorf("a's result = %+v, want a terminal refusal that keeps its bundle and holds nothing", got)
	}
	if _, err := os.Stat(got.Bundle); err != nil {
		t.Errorf("the kept bundle: %v", err)
	}
	if mf := mustManifest(t, dir); len(repoNamed(t, mf, "a").Returned) != 0 {
		t.Errorf("a refused bundle's heads were recorded: %+v", repoNamed(t, mf, "a").Returned)
	}
	if refs, err := os.ReadDir(filepath.Join(dir, returnedDir)); err == nil {
		for _, r := range refs {
			if gitRun(t, f.g, filepath.Join(dir, returnedDir, r.Name()), "for-each-ref") != "" {
				t.Errorf("%s holds refs after a refusal", r.Name())
			}
		}
	}
	if after := withoutPins(personState(t, f.g, a.Path), made.ID); after != before {
		t.Errorf("the person's repository changed:\nbefore %s\nafter  %s", before, after)
	}
	if _, err := f.m.Bring(ctx, f.srcID, made.ID); err == nil {
		t.Error("Bring of a refused return succeeded")
	}
}

// TestSweepKeepsAReturnedDerivedPlaceWhateverBecameOfItsSource: the place is listed
// as kept with its held work, and Bring still works; with the source gone it is kept
// the same, and nothing is dropped.
func TestSweepKeepsAReturnedDerivedPlaceWhateverBecameOfItsSource(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	find := func(swept []agentworkspace.Swept) *agentworkspace.Swept {
		for i, s := range swept {
			if s.ID == id {
				return &swept[i]
			}
		}
		return nil
	}
	swept, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s := find(swept); s == nil || s.Action != sweepKept {
		t.Fatalf("source alive: sweep listed %+v, want the place kept", s)
	}
	// The source ends and its directory is gone.
	if err := os.RemoveAll(f.srcDir); err != nil {
		t.Fatal(err)
	}
	f.m.mu.Lock()
	delete(f.m.live, f.srcID)
	f.m.mu.Unlock()
	swept, err = f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s := find(swept); s == nil || s.Action != sweepKept || s.Returned != nil {
		t.Fatalf("source gone: sweep listed %+v, want the place kept", s)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.srcDir), id, returnedDir)); err != nil {
		t.Errorf("the held work is gone: %v", err)
	}
}

// TestBringRacingTheEndOfItsSourceDoesNotWaitOnItself: Bring takes the turn of the
// place it brings into and nothing of the returned place, and ending the source
// takes its own turn alone. Neither waits on the other.
func TestBringRacingTheEndOfItsSourceDoesNotWaitOnItself(t *testing.T) {
	f := newDeriveFixture(t)
	id, _ := f.deriveWork(t)
	done := make(chan struct{}, 2)
	go func() { f.m.Bring(context.Background(), f.srcID, id); done <- struct{}{} }()
	go func() { f.m.Return(context.Background(), f.srcID); done <- struct{}{} }()
	for range 2 {
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Fatal("a Bring and the return of its source wait on each other")
		}
	}
}

func TestTheFetchOfABringHasATimeout(t *testing.T) {
	old := bringTimeout
	bringTimeout = 100 * time.Millisecond
	defer func() { bringTimeout = old }()
	clone := t.TempDir()
	mkdir(t, filepath.Join(clone, ".git"))
	bundle := filepath.Join(t.TempDir(), "b.bundle")
	writeFile(t, bundle, "bundle")
	ex := blockingExec{}
	var err error
	within(t, 20*time.Second, func() {
		err = bringIn(context.Background(), ex, bringRepo{path: "/p", clone: clone, bundle: bundle})
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(clone, ".git", "workspace-in")); len(entries) != 0 {
		t.Errorf("the bundle file is left in the place: %d entries", len(entries))
	}
}

// blockingExec is an executor whose calls last until their context ends.
type blockingExec struct{}

func (blockingExec) Exec(ctx context.Context, _, _ []string, _ string, _ io.Reader) ([]byte, []byte, int, error) {
	<-ctx.Done()
	return nil, nil, -1, ctx.Err()
}

func (blockingExec) ExecStream(ctx context.Context, _, _ []string, _ string, _ io.Reader, _, _ io.Writer) (int, error) {
	<-ctx.Done()
	return -1, ctx.Err()
}
