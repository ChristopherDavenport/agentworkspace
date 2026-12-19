package checkout

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// localExec is a placeExec that runs each argv on this machine, as production
// runs it in the place, with the environment scriptEnv gives. fail, when set, is
// asked about each call before it runs and may replace it with an error.
type localExec struct {
	t    *testing.T
	fail func(argv []string) error
}

func (e *localExec) run(argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if e.fail != nil {
		if err := e.fail(argv); err != nil {
			return 0, err
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = scriptEnv(e.t)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

func (e *localExec) Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) ([]byte, []byte, int, error) {
	var out, errb bytes.Buffer
	exit, err := e.run(argv, stdin, &out, &errb)
	return out.Bytes(), errb.Bytes(), exit, err
}

func (e *localExec) ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return e.run(argv, stdin, stdout, stderr)
}

// snapshotFixture is a person's repository with a .gitignore, a tracked file
// and a secret, and the clone a place starts from. The repository the place
// would see at rc.Path is the clone, so the returned rc names it there.
type snapshotFixture struct {
	g      *Git
	person string
	rc     ManifestRepo
	m      *DockerMaker
	ex     *localExec
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	t.Helper()
	g := testGit(t)
	dir := t.TempDir()
	person := filepath.Join(dir, "person")
	newRepo(t, g, person)
	commit(t, g, person, ".gitignore", "ignored.log\n")
	commit(t, g, person, "t.txt", "tracked\n")
	commit(t, g, person, "secret.txt", "original\n")
	rc := landCloneOf(t, g, person, dir, "")
	place := rc
	place.Path = rc.Clone
	return &snapshotFixture{g: g, person: person, rc: place, m: makerIn(t, g, t.TempDir(), newFakeDocker()), ex: &localExec{t: t}}
}

// work makes a committed change, an uncommitted tracked change, an untracked
// file and an ignored one in the clone.
func (f *snapshotFixture) work(t *testing.T) {
	t.Helper()
	commit(t, f.g, f.rc.Clone, "c.txt", "committed\n")
	writeFile(t, filepath.Join(f.rc.Clone, "t.txt"), "changed\n")
	writeFile(t, filepath.Join(f.rc.Clone, "u.txt"), "untracked\n")
	writeFile(t, filepath.Join(f.rc.Clone, "ignored.log"), "ignored\n")
}

// state is what the snapshot must leave as it was.
type placeState struct{ status, head, stash, index, refs string }

func (f *snapshotFixture) state(t *testing.T) placeState {
	t.Helper()
	index, err := os.ReadFile(filepath.Join(f.rc.Clone, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return placeState{
		status: gitRun(t, f.g, f.rc.Clone, "status", "--porcelain", "--untracked-files=all"),
		head:   gitRun(t, f.g, f.rc.Clone, "rev-parse", "HEAD"),
		stash:  gitRun(t, f.g, f.rc.Clone, "stash", "list"),
		index:  string(index),
		refs:   gitRun(t, f.g, f.rc.Clone, "for-each-ref"),
	}
}

func (f *snapshotFixture) noTemporaries(t *testing.T, bundle string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.rc.Clone, ".git", "agentworkspace-pack.index")); err == nil {
		t.Error("the temporary index is still in the place")
	}
	if _, err := os.Stat(bundle + ".tmp"); err == nil {
		t.Error("the temporary bundle file is still on the host")
	}
}

// intakeOf takes the snapshot's bundle into a kept repository with the person's
// objects as alternates, and returns it.
func (f *snapshotFixture) intakeOf(t *testing.T, bundle string) (dest string, err error) {
	t.Helper()
	objects := filepath.Join(f.person, ".git", "objects")
	dest = filepath.Join(t.TempDir(), "kept.git")
	scratch := t.TempDir()
	_, err = takeBundle(context.Background(), f.g, intake{
		Bundle: bundle, Scratch: scratch, Dest: dest,
		DestAlternates: []string{objects}, ScratchAlternates: []string{objects},
		RefPrefix: "refs/derive/", Starts: []string{f.rc.StartHead},
	}, []string{f.rc.Clone})
	return dest, err
}

func TestSnapshotHoldsTheWorkAndLeavesThePlaceAlone(t *testing.T) {
	f := newSnapshotFixture(t)
	f.work(t)
	before := f.state(t)
	bundle := filepath.Join(t.TempDir(), "snap.bundle")

	snap, err := f.m.snapshotRepo(context.Background(), f.ex, f.rc, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Clean || snap.Bundle != bundle || !validOID(snap.Commit, f.rc.StartHead) || !validOID(snap.Tree, f.rc.StartHead) {
		t.Fatalf("snapshot = %+v", snap)
	}
	if after := f.state(t); after != before {
		t.Errorf("the place changed:\nbefore %+v\nafter  %+v", before, after)
	}
	f.noTemporaries(t, bundle)

	dest, err := f.intakeOf(t, bundle)
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"c.txt": "committed", "t.txt": "changed", "u.txt": "untracked", "secret.txt": "original"} {
		if got := gitRun(t, f.g, dest, "show", snap.Commit+":"+file); got != want {
			t.Errorf("%s in the kept quarantine = %q, want %q", file, got, want)
		}
	}
	if _, err := f.g.Run(context.Background(), dest, "cat-file", "-e", snap.Commit+":ignored.log"); err == nil {
		t.Error("the ignored file is in the snapshot")
	}
	// pinPath-style: the snapshot's tree reads from the kept repository alone.
	if tree := gitRun(t, f.g, dest, "rev-parse", snap.Commit+"^{tree}"); tree != snap.Tree {
		t.Errorf("tree of the commit = %s, the script said %s", tree, snap.Tree)
	}
}

func TestSnapshotOfACleanCloneCarriesNothing(t *testing.T) {
	f := newSnapshotFixture(t)
	bundle := filepath.Join(t.TempDir(), "snap.bundle")
	snap, err := f.m.snapshotRepo(context.Background(), f.ex, f.rc, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Clean || snap.Commit != f.rc.StartHead || snap.Bundle != "" {
		t.Errorf("snapshot = %+v, want clean at the start head %s", snap, f.rc.StartHead)
	}
	if _, err := os.Stat(bundle); err == nil {
		t.Error("a clean snapshot wrote a bundle")
	}
}

func TestSnapshotCleansUpAfterAFailedBundle(t *testing.T) {
	f := newSnapshotFixture(t)
	f.work(t)
	before := f.state(t)
	bundle := filepath.Join(t.TempDir(), "snap.bundle")
	// The bundle step dies after it holds the ref, as a killed script would.
	f.ex.fail = func(argv []string) error {
		if len(argv) > 2 && argv[2] == SnapshotBundleScript {
			hold := exec.Command("/bin/sh", "-c", `git -C "$1" update-ref "$2" "$3"`, "sh", argv[4], argv[6], argv[5])
			hold.Env = scriptEnv(t)
			if out, err := hold.CombinedOutput(); err != nil {
				t.Fatalf("hold the ref: %v: %s", err, out)
			}
			return errors.New("the place went away")
		}
		return nil
	}
	if _, err := f.m.snapshotRepo(context.Background(), f.ex, f.rc, bundle); err == nil {
		t.Fatal("a failed bundle step gave a snapshot")
	}
	if after := f.state(t); after != before {
		t.Errorf("the place changed after a failure:\nbefore %+v\nafter  %+v", before, after)
	}
	f.noTemporaries(t, bundle)
}

func TestSnapshotBundlePastTheLimitIsCut(t *testing.T) {
	f := newSnapshotFixture(t)
	f.work(t)
	f.m.o.MaxBundle = 16
	bundle := filepath.Join(t.TempDir(), "snap.bundle")
	_, err := f.m.snapshotRepo(context.Background(), f.ex, f.rc, bundle)
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	f.noTemporaries(t, bundle)
	if _, err := os.Stat(bundle); err == nil {
		t.Error("a bundle past the limit was kept")
	}
	if refs := gitRun(t, f.g, f.rc.Clone, "for-each-ref", "--format=%(refname)"); strings.Contains(refs, "snapshot-") {
		t.Errorf("a snapshot ref is left: %s", refs)
	}
}

func TestSnapshotRefusesWhatThePlaceSaysIsNotAnOID(t *testing.T) {
	f := newSnapshotFixture(t)
	for name, out := range map[string]string{
		"two lines":   "clean " + f.rc.StartTree + "\nclean " + f.rc.StartTree + "\n",
		"short":       "commit abc def\n",
		"option":      "commit " + f.rc.StartTree + " --upload-pack=x\n",
		"upper case":  "commit " + strings.ToUpper(f.rc.StartTree) + " " + f.rc.StartHead + "\n",
		"wrong clean": "clean " + f.rc.StartHead + "\n",
		"nothing":     "",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseSnapshot(out, f.rc); err == nil {
				t.Errorf("%q was taken", out)
			}
		})
	}
}

// TestSnapshotLeavesAForgedObjectOutOfItsBundle plants a loose object in the clone
// under the id of a blob the person's repository holds, with other content. The
// blob is in the start commit, so the snapshot's bundle, which is the commits past
// it, does not carry it: the objects the bundle's pack would hold, listed in the
// clone with the start as the exclusion, do not name the blob, and the kept
// quarantine reads the person's content. The snapshot and the intake both succeed;
// it is the bundle's range that keeps the forged object out.
func TestSnapshotLeavesAForgedObjectOutOfItsBundle(t *testing.T) {
	f := newSnapshotFixture(t)
	blob := gitRun(t, f.g, f.person, "rev-parse", "HEAD:secret.txt")
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	zw.Write([]byte("blob 5\x00evil\n"))
	zw.Close()
	loose := filepath.Join(f.rc.Clone, ".git", "objects", blob[:2], blob[2:])
	if err := os.MkdirAll(filepath.Dir(loose), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose, buf.Bytes(), 0o400); err != nil {
		t.Fatal(err)
	}
	commit(t, f.g, f.rc.Clone, "c.txt", "committed\n")
	bundle := filepath.Join(t.TempDir(), "snap.bundle")
	snap, err := f.m.snapshotRepo(context.Background(), f.ex, f.rc, bundle)
	if err != nil {
		t.Fatalf("the snapshot: %v", err)
	}
	sent := gitRun(t, f.g, f.rc.Clone, "rev-list", "--objects", snap.Commit, "^"+f.rc.StartHead)
	if strings.Contains(sent, blob) {
		t.Errorf("the forged blob %s is among the objects the bundle carries:\n%s", blob, sent)
	}
	dest, err := f.intakeOf(t, bundle)
	if err != nil {
		t.Fatalf("the intake: %v", err)
	}
	if got := gitRun(t, f.g, dest, "show", snap.Commit+":secret.txt"); got != "original" {
		t.Errorf("secret.txt in the kept quarantine = %q, want the person's content", got)
	}
}
