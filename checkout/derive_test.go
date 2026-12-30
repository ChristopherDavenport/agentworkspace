package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// localDocker is a container.Docker that runs the in-place scripts of the pack
// and the snapshot on this machine, over the clone each place's container would
// mount at a repository's path: the container is told by its name, and the
// clone is the one its manifest records for that path. Everything else goes to
// the fake.
type localDocker struct {
	*sweepDocker
	t     *testing.T
	state string

	// builds counts the baseline builds that ran, and lastBuild is the docker
	// command line of the last. build, when set, plays the build's container: it is
	// given the mounts by target, and returns the exit statuses the script would
	// write, its output and an error for a container that fails.
	bmu       sync.Mutex
	builds    int
	lastBuild string
	build     func(ctx context.Context, mounts map[string]buildMount) (exits []int, out string, err error)
	// step plays a run command's container, which has no status directory: it gets
	// the docker command line, the mounts and the command, and returns the exit
	// status, the output and an error for a container that fails. Every call is kept
	// in steps.
	step  func(ctx context.Context, args []string, mounts map[string]buildMount, cmd []string) (exit int, out string, err error)
	steps []string
	// stepBoxes are the mounts of each container a plan's build step started, by the
	// container's id: its commands are execs in it, played by step too.
	stepBoxes map[string]map[string]buildMount
}

var stepName = regexp.MustCompile(`-s[0-9]+$`)

// buildMount is one --mount of a docker run line.
type buildMount struct {
	src      string
	readOnly bool
	volume   bool
}

// parseMounts is the --mount options of a docker run line, by target.
func parseMounts(args []string) map[string]buildMount {
	out := map[string]buildMount{}
	for i, a := range args {
		if a != "--mount" || i+1 >= len(args) {
			continue
		}
		var m buildMount
		dst := ""
		for _, kv := range strings.Split(args[i+1], ",") {
			switch k, v, _ := strings.Cut(kv, "="); k {
			case "src":
				m.src = v
			case "dst":
				dst = v
			case "readonly":
				m.readOnly = true
			case "type":
				m.volume = v == "volume"
			}
		}
		out[dst] = m
	}
	return out
}

// runStep plays a run command's container.
func (d *localDocker) runStep(ctx context.Context, args, cmd []string, stdout io.Writer, boxMounts ...map[string]buildMount) (int, error) {
	d.bmu.Lock()
	d.steps = append(d.steps, strings.Join(args, " "))
	step := d.step
	d.bmu.Unlock()
	// step is given the plan's command, without the shell that joins its outputs.
	if join := container.JoinOutput([]string{"x"}); len(cmd) >= len(join) && slices.Equal(cmd[:len(join)-1], join[:len(join)-1]) {
		cmd = cmd[len(join)-1:]
	}
	exit, out := 0, ""
	if step != nil {
		var err error
		mounts := parseMounts(args)
		if len(boxMounts) > 0 {
			mounts = boxMounts[0]
		}
		if exit, out, err = step(ctx, args, mounts, cmd); err != nil {
			return -1, err
		}
	}
	io.WriteString(stdout, out)
	return exit, nil
}

// runBuild plays a baseline build's container.
func (d *localDocker) runBuild(ctx context.Context, args []string, stdout io.Writer) (int, error) {
	joined := strings.Join(args, " ")
	d.bmu.Lock()
	d.builds++
	d.lastBuild = joined
	build := d.build
	d.bmu.Unlock()
	mounts := parseMounts(args)
	status := mounts[baselineStatusTarget].src
	exits, out := []int{0}, "built\n"
	if build != nil {
		var err error
		if exits, out, err = build(ctx, mounts); err != nil {
			return -1, err
		}
	}
	// A hook that returns no statuses wrote the status file itself.
	if exits != nil {
		var lines []string
		for _, e := range exits {
			lines = append(lines, strconv.Itoa(e))
		}
		if err := os.WriteFile(filepath.Join(status, "exit"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			d.t.Error(err)
		}
	}
	io.WriteString(stdout, out)
	return 0, nil
}

// placeOf is the id of the place whose container has the id cid, or "".
func (d *localDocker) placeOf(cid string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b := d.boxes[cid]; b != nil {
		return strings.TrimPrefix(b.name, placePrefix)
	}
	return ""
}

func (d *localDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	// A build step's container: its mounts are kept, and the commands run in it.
	if len(args) > 1 && args[0] == "run" && slices.Contains(args, "-d") && slices.Contains(args, "--init") {
		if i := slices.Index(args, "--name"); i >= 0 && stepName.MatchString(args[i+1]) {
			var buf bytes.Buffer
			exit, err := d.sweepDocker.Run(ctx, args, stdin, &buf, stderr)
			if err == nil && exit == 0 {
				d.bmu.Lock()
				if d.stepBoxes == nil {
					d.stepBoxes = map[string]map[string]buildMount{}
				}
				d.stepBoxes[strings.TrimSpace(buf.String())] = parseMounts(args)
				d.bmu.Unlock()
			}
			io.WriteString(stdout, buf.String())
			return exit, err
		}
	}
	if len(args) > 0 && args[0] == "exec" {
		d.bmu.Lock()
		var mounts map[string]buildMount
		cmdAt := -1
		for i, a := range args {
			if m, ok := d.stepBoxes[a]; ok {
				mounts, cmdAt = m, i+1
				break
			}
		}
		d.bmu.Unlock()
		if cmdAt >= 0 {
			return d.runStep(ctx, args, args[cmdAt:], stdout, mounts)
		}
	}
	// A rerun's one-shot runs a pack script over the place its label names.
	if c := slices.Index(args, "-c"); len(args) > 0 && args[0] == "run" && c >= 0 && c+3 <= len(args) && isPackScript(args[c+1]) {
		for _, a := range args {
			if id, ok := strings.CutPrefix(a, checkoutLabel+"="); ok {
				return d.script(args[c+1], id, args[c+3:], stdin, stdout, stderr)
			}
		}
	}
	if len(args) > 0 && args[0] == "run" && slices.Contains(args, "--rm") {
		if strings.Contains(strings.Join(args, " "), baselineStatusTarget) {
			return d.runBuild(ctx, args, stdout)
		}
		// A run command's container: not the one that empties an overlay directory.
		if i := slices.Index(args, "sha256:"+strings.Repeat("a", 64)); i >= 0 && !slices.Contains(args, "--cap-add") {
			cmd := slices.Clone(args[i+1:])
			if e := slices.Index(args, "--entrypoint"); e >= 0 && e+1 < len(args) {
				cmd = append([]string{args[e+1]}, cmd...)
			}
			return d.runStep(ctx, args, cmd, stdout)
		}
	}
	for i := 1; i+3 < len(args); i++ {
		if args[i] != "/bin/sh" || args[i+1] != "-c" || d.placeOf(args[i-1]) == "" {
			continue
		}
		script := args[i+2]
		if script == KillScript {
			return 0, nil
		}
		if !isPackScript(script) && script != SnapshotScript && script != NamedSnapshotScript && script != TreeScript && script != SnapshotBundleScript && script != snapshotDropScript && script != BringScript {
			break
		}
		return d.script(script, d.placeOf(args[i-1]), args[i+4:], stdin, stdout, stderr)
	}
	return d.sweepDocker.Run(ctx, args, stdin, stdout, stderr)
}

// script runs one of the in-place scripts over the clones of the place id.
func (d *localDocker) script(script, id string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	mf, err := ReadManifest(filepath.Join(d.state, id))
	if err != nil {
		d.t.Fatal(err)
	}
	mapped := append([]string{}, args...)
	for k, a := range mapped {
		for _, r := range mf.Repos {
			if a == r.Path {
				mapped[k] = r.Clone
			} else if rest, ok := strings.CutPrefix(a, r.Path+"/"); ok {
				mapped[k] = filepath.Join(r.Clone, rest)
			}
		}
	}
	// What a script prints names the clone; the place would say the repository's
	// path, so it is put back, except in a bundle.
	out := stdout
	var printed bytes.Buffer
	unmap := script != BundleScript && script != SnapshotBundleScript
	if unmap {
		out = &printed
	}
	exit := runPackScript(d.t, script, mapped, stdin, out, stderr)
	if unmap {
		text := printed.String()
		for _, r := range mf.Repos {
			text = strings.ReplaceAll(text, r.Clone, r.Path)
		}
		io.WriteString(stdout, text)
	}
	return exit, nil
}

// deriveFixture is a made place over a folder of two repositories, a and b, on
// a docker that runs the in-place scripts for real.
type deriveFixture struct {
	*dockerFixture
	ld     *localDocker
	srcID  string
	srcDir string
}

func newDeriveFixture(t *testing.T) *deriveFixture {
	t.Helper()
	return newDeriveFixtureWith(t, nil)
}

// newDeriveFixtureWith is newDeriveFixture with prep run over the folder before
// the place is made, so the person's own state is part of its start.
func newDeriveFixtureWith(t *testing.T, prep func(ws string)) *deriveFixture {
	t.Helper()
	f := newDockerFixture(t)
	if prep != nil {
		prep(f.ws)
	}
	state, err := resolvedDir(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ld := &localDocker{sweepDocker: newSweepDocker(&packDocker{fakeDocker: f.docker}), t: t, state: state}
	f.m.o.Docker = ld
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	df := &deriveFixture{dockerFixture: f, ld: ld, srcID: made.ID, srcDir: filepath.Join(state, made.ID)}
	return df
}

// repo is the manifest record of the source's repository named name.
func (f *deriveFixture) repo(t *testing.T, name string) ManifestRepo {
	t.Helper()
	return repoNamed(t, mustManifest(t, f.srcDir), name)
}

func repoNamed(t *testing.T, mf Manifest, name string) ManifestRepo {
	t.Helper()
	for _, r := range mf.Repos {
		if filepath.Base(r.Path) == name {
			return r
		}
	}
	t.Fatalf("the manifest has no repository %s", name)
	return ManifestRepo{}
}

// work leaves a committed change, an uncommitted tracked change and an
// untracked file in the source's clone of a.
func (f *deriveFixture) work(t *testing.T) ManifestRepo {
	t.Helper()
	a := f.repo(t, "a")
	commit(t, f.g, a.Clone, "c.txt", "committed\n")
	writeFile(t, filepath.Join(a.Clone, "README"), "changed\n")
	writeFile(t, filepath.Join(a.Clone, "u.txt"), "untracked\n")
	return a
}

func (f *deriveFixture) sourceState(t *testing.T, a ManifestRepo) placeState {
	t.Helper()
	index, err := os.ReadFile(filepath.Join(a.Clone, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	return placeState{
		status: gitRun(t, f.g, a.Clone, "status", "--porcelain", "--untracked-files=all"),
		head:   gitRun(t, f.g, a.Clone, "rev-parse", "HEAD"),
		stash:  gitRun(t, f.g, a.Clone, "stash", "list"),
		index:  string(index),
		refs:   gitRun(t, f.g, a.Clone, "for-each-ref"),
	}
}

func TestDeriveMakesAPlaceFromTheSourcesWork(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a := f.work(t)
	before := f.sourceState(t, a)

	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if after := f.sourceState(t, a); after != before {
		t.Errorf("the source changed:\nbefore %+v\nafter  %+v", before, after)
	}
	if f.m.live[f.srcID] == nil {
		t.Error("the source is not running in the maker any more")
	}
	if !strings.Contains(strings.Join(made.Notes, "\n"), f.srcID) {
		t.Errorf("notes = %q, want one naming the source", made.Notes)
	}

	dir := filepath.Join(filepath.Dir(f.srcDir), made.ID)
	dmf := mustManifest(t, dir)
	if dmf.DerivedFrom != f.srcID || !dmf.Made || dmf.Mode != "" || dmf.Persistent {
		t.Errorf("derived manifest: from %q made %t mode %q persistent %t", dmf.DerivedFrom, dmf.Made, dmf.Mode, dmf.Persistent)
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 1 || kids[0].ID != made.ID {
		t.Errorf("Derived of the source = %+v, %v; want [%s]", kids, err, made.ID)
	}
	da := repoNamed(t, dmf, "a")
	if da.StartHead != a.StartHead || da.StartTree != a.StartTree || !da.Pin || da.PinFrom || da.Snapshot == "" || da.Clone == a.Clone {
		t.Errorf("derived repo = %+v, source repo = %+v", da, a)
	}
	if got := len(dmf.Repos); got != 2 {
		t.Errorf("the derived place holds %d repositories, want 2", got)
	}

	// The work is in the derived clone, as the source had it.
	for file, want := range map[string]string{"c.txt": "committed\n", "README": "changed\n", "u.txt": "untracked\n"} {
		got, err := os.ReadFile(filepath.Join(da.Clone, file))
		if err != nil || string(got) != want {
			t.Errorf("%s in the derived clone = %q, %v; want %q", file, got, err, want)
		}
	}
	if head := gitRun(t, f.g, da.Clone, "rev-parse", "HEAD"); head != da.Snapshot {
		t.Errorf("derived HEAD = %s, want the snapshot %s", head, da.Snapshot)
	}
	if br := gitRun(t, f.g, da.Clone, "symbolic-ref", "HEAD"); br != "refs/heads/derived" {
		t.Errorf("derived branch = %s", br)
	}
	if st := gitRun(t, f.g, da.Clone, "status", "--porcelain"); st != "" {
		t.Errorf("the derived clone is not clean: %q", st)
	}

	borrowsNothing(t, f.g, da.Clone)
	// The pin is the source's, and the quarantine is kept.
	if tree, err := pinTree(ctx, f.g, pinPathOf(dir, da.Clone)); err != nil || tree != a.StartTree {
		t.Errorf("derived pin tree = %q, %v; want %s", tree, err, a.StartTree)
	}
	if _, err := os.Stat(filepath.Join(dir, quarantineDir, "a.git")); err != nil {
		t.Errorf("no kept quarantine: %v", err)
	}
	// The container has the same host paths mounted: each clone at its repository.
	run := requireCalls(t, f.docker, "run -d --init", true)
	last := run[len(run)-1]
	if !strings.Contains(last, "src="+da.Clone+",dst="+a.Path) {
		t.Errorf("the derived container does not mount its clone at %s: %s", a.Path, last)
	}
}

// hiddenCommit makes in the person's repository at repo a commit on a root of its own
// that no ref names, with the file secret.txt, and returns it.
func hiddenCommit(t *testing.T, g *Git, repo string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, file, "hidden\n")
	blob := gitRun(t, g, repo, "hash-object", "-w", file)
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
	for _, args := range [][]string{{"update-index", "--add", "--cacheinfo", "100644," + blob + ",secret.txt"}} {
		if _, err := g.RunWith(context.Background(), repo, index, args...); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := g.RunWith(context.Background(), repo, index, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	out, err := g.RunWith(context.Background(), repo, pinIdentity, "commit-tree", strings.TrimSpace(string(tree)), "-m", "hidden")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// graft makes HEAD of the clone a commit that names hidden, which the clone does not
// have, as its second parent. The shallow file lets git there go on past it.
func graft(t *testing.T, g *Git, clone, hidden string) {
	t.Helper()
	head := gitRun(t, g, clone, "rev-parse", "HEAD")
	raw := fmt.Sprintf("tree %s\nparent %s\nparent %s\nauthor A <a@example.com> 0 +0000\ncommitter A <a@example.com> 0 +0000\n\ngraft\n",
		gitRun(t, g, clone, "rev-parse", "HEAD^{tree}"), head, hidden)
	file := filepath.Join(t.TempDir(), "commit")
	writeFile(t, file, raw)
	oid := gitRun(t, g, clone, "hash-object", "-t", "commit", "-w", "--literally", file)
	writeFile(t, filepath.Join(clone, ".git", "shallow"), oid+"\n")
	gitRun(t, g, clone, "update-ref", "HEAD", oid)
}

// TestADerivedPlaceShowsNothingTheSourceCouldOnlyName: an agent that knows the id of
// a commit its place does not have (from a log, a forge) cannot read it by making it
// a parent and having the host, whose repositories borrow the person's objects,
// follow it.
func TestADerivedPlaceShowsNothingTheSourceCouldOnlyName(t *testing.T) {
	ctx := context.Background()
	var hidden string
	prep := func(t *testing.T) *deriveFixture {
		g := testGit(t)
		return newDeriveFixtureWith(t, func(ws string) { hidden = hiddenCommit(t, g, filepath.Join(ws, "a")) })
	}
	t.Run("derive", func(t *testing.T) {
		f := prep(t)
		a := f.repo(t, "a")
		graft(t, f.g, a.Clone, hidden)
		writeFile(t, filepath.Join(a.Clone, "README"), "changed\n")
		made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
		if err == nil {
			da := repoNamed(t, mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)), "a")
			_, cerr := f.g.Run(ctx, da.Clone, "cat-file", "-e", hidden)
			t.Fatalf("a snapshot that names a commit the place does not have was taken; the derived place has it: %t", cerr == nil)
		}
		if !strings.Contains(err.Error(), "does not hold") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("bring", func(t *testing.T) {
		f := prep(t)
		made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
		if err != nil {
			t.Fatal(err)
		}
		da := repoNamed(t, mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)), "a")
		graft(t, f.g, da.Clone, hidden)
		out, err := f.m.Return(ctx, made.ID)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(out.Repos, func(r agentworkspace.ReturnedRepo) bool { return r.Path == "a" }); i < 0 || out.Repos[i].Held || !strings.Contains(out.Repos[i].Err, "does not hold") {
			t.Errorf("Return = %+v, want a refused", out.Repos)
		}
		if _, err := f.m.Bring(ctx, f.srcID, made.ID); err == nil {
			t.Error("the work was brought")
		}
		if _, err := f.g.Run(ctx, f.repo(t, "a").Clone, "cat-file", "-e", hidden); err == nil {
			t.Error("the source has the commit now")
		}
	})
}

// TestDeriveFromAPlaceWhoseStartRefIsGone: a place made before v0.0.35 recorded each
// ref of the repository, also one the person has since deleted and pruned.
func TestDeriveFromAPlaceWhoseStartRefIsGone(t *testing.T) {
	f := newDeriveFixture(t)
	a := f.work(t)
	if err := UpdateManifest(f.srcDir, func(mf *Manifest) {
		for i := range mf.Repos {
			if mf.Repos[i].Path == a.Path {
				mf.Repos[i].StartRefs["refs/heads/deleted"] = strings.Repeat("d", 40)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	id, out := f.deriveWork(t)
	for _, r := range out.Repos {
		if r.Path == "a" && !r.Held {
			t.Errorf("a's result = %+v, want held work", r)
		}
	}
	da := repoNamed(t, mustManifest(t, f.childDir(id)), "a")
	if _, ok := da.StartRefs["refs/heads/deleted"]; ok || len(da.StartRefs) != len(a.StartRefs) {
		t.Errorf("start refs of the derived place = %v", da.StartRefs)
	}
}

func TestDeriveOfACleanSourceStartsAtTheStartTree(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixtureWith(t, func(ws string) {
		writeFile(t, filepath.Join(ws, "a", "mine.txt"), "the person's own, untracked\n")
	})
	a := f.repo(t, "a")
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dmf := mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID))
	da := repoNamed(t, dmf, "a")
	if parent := gitRun(t, f.g, da.Clone, "rev-parse", "HEAD^"); parent != a.StartHead {
		t.Errorf("the start commit's parent = %s, want the start head %s", parent, a.StartHead)
	}
	if tree := gitRun(t, f.g, da.Clone, "rev-parse", "HEAD^{tree}"); tree != a.StartTree {
		t.Errorf("the start commit's tree = %s, want the start tree %s", tree, a.StartTree)
	}
	if got, err := os.ReadFile(filepath.Join(da.Clone, "mine.txt")); err != nil || !strings.Contains(string(got), "untracked") {
		t.Errorf("the person's untracked file in the derived clone = %q, %v", got, err)
	}
}

func TestDeriveRunsNoFilterDriverOfThePerson(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	f := newDeriveFixture(t)
	a := f.repo(t, "a")
	filterFiles(t, f.g, a.Clone) // the agent's .gitattributes, committed in the place
	m := [3]string{}
	m[0], m[1], m[2] = filterDrivers(t)
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Fatal(err)
	}
	if ran := markers(t, m[:]...); len(ran) > 0 {
		t.Errorf("the person's filter drivers ran over the derived tree: %v", ran)
	}
}

func TestDeriveRefusesASourceItCannotDeriveFrom(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		mutate func(t *testing.T, f *deriveFixture)
		want   string
	}{
		{"rw mode", func(t *testing.T, f *deriveFixture) {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Mode = rwModeName })
		}, "rw mode"},
		{"returning", func(t *testing.T, f *deriveFixture) {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Returning = true })
		}, "returned"},
		{"not running", func(t *testing.T, f *deriveFixture) {
			f.m.live[f.srcID].ended = true
		}, "not running"},
		{"no pin", func(t *testing.T, f *deriveFixture) {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Repos[0].Pin = false })
		}, "pins"},
		{"nested", func(t *testing.T, f *deriveFixture) {
			mustUpdate(t, f.srcDir, func(m *Manifest) { m.Repos[0].Gitlinks = map[string]string{"x": strings.Repeat("a", 40)} })
		}, "nested"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeriveFixture(t)
			tc.mutate(t, f)
			_, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
			if !errors.Is(err, agentworkspace.ErrNotDerivable) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrNotDerivable naming %q", err, tc.want)
			}
			if entries, _ := stateEntries(f.state); len(entries) != 1 {
				t.Errorf("a refused derive left %d entries in the state directory, want the source alone", len(entries))
			}
		})
	}
}

func mustUpdate(t *testing.T, dir string, update func(*Manifest)) {
	t.Helper()
	if err := UpdateManifest(dir, update); err != nil {
		t.Fatal(err)
	}
}

func TestDeriveRefusesAWiderPlace(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	// The maker allows allow-networks, so a request for one is judged against
	// the source's network, which is none.
	f.m.o.Networks = []string{"none", "allow"}
	f.m.o.PlaceProxy = &container.ProxySidecar{Binary: proxyProgram(t)}
	tests := []struct {
		name string
		req  agentworkspace.DeriveRequest
	}{
		{"cpus", agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{CPUs: 8}}},
		{"memory", agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{MemoryBytes: 1 << 40}}},
		{"pids", agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{PIDs: 1 << 20}}},
		{"allow over none", agentworkspace.DeriveRequest{Network: &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: []string{"example.com"}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.m.Derive(ctx, f.srcID, tc.req); !errors.Is(err, agentworkspace.ErrWider) {
				t.Fatalf("err = %v, want ErrWider", err)
			}
		})
	}
	if entries, _ := stateEntries(f.state); len(entries) != 1 {
		t.Errorf("refused derives left %d entries in the state directory, want the source alone", len(entries))
	}

	// A narrower request is taken: fewer CPUs.
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Limits: agentworkspace.MakeLimits{CPUs: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)).Limits; got.CPUs != 1 || got.PIDs != 256 {
		t.Errorf("derived limits = %+v, want 1 cpu and the source's pids", got)
	}
}

func TestDeriveRefusesAHostTheSourceDoesNotReach(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	// Make the source an allow place by its manifest: it reaches one host.
	mustUpdate(t, f.srcDir, func(m *Manifest) {
		m.Network = &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: []string{"a.example"}}
	})
	f.m.o.Networks = []string{"none", "allow"}
	f.m.o.PlaceProxy = &container.ProxySidecar{Binary: proxyProgram(t)}
	req := agentworkspace.DeriveRequest{Network: &agentworkspace.PlaceNetwork{Mode: "allow", Hosts: []string{"b.example"}}}
	if _, err := f.m.Derive(ctx, f.srcID, req); !errors.Is(err, agentworkspace.ErrWider) {
		t.Fatalf("err = %v, want ErrWider", err)
	}
	// None is always allowed.
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Network: &agentworkspace.PlaceNetwork{Mode: "none"}}); err != nil {
		t.Fatal(err)
	}
}

func TestTheCapRefusesAtTheLimitAndFreesASlotOnAbandon(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.m.o.MaxPlaces = 2 // the source and one more
	first, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if !errors.Is(err, agentworkspace.ErrTooManyPlaces) || !strings.Contains(err.Error(), "cap is 2") {
		t.Fatalf("err = %v, want ErrTooManyPlaces naming the cap", err)
	}
	if _, err := f.m.Make(ctx, makeRequest(f.ws)); !errors.Is(err, agentworkspace.ErrTooManyPlaces) {
		t.Fatalf("Make past the cap: err = %v, want ErrTooManyPlaces", err)
	}
	if _, err := f.m.Abandon(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 1 || kids[0].State != agentworkspace.StateGone || kids[0].Reason != "abandoned" {
		t.Errorf("Derived after the abandon = %+v, %v; want the place gone, abandoned", kids, err)
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Fatalf("a slot was not freed by the abandon: %v", err)
	}
}

func TestANegativeCapIsRefused(t *testing.T) {
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), User: currentUser(), MaxPlaces: -1}); err == nil {
		t.Error("a negative MaxPlaces was accepted")
	}
}

func TestAbandoningTheSourceLeavesItsDerivedPlaces(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.work(t)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.m.Abandon(ctx, f.srcID)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(out.Notes, "\n"); strings.Contains(notes, made.ID) || strings.Contains(notes, "derived") {
		t.Errorf("the source's abandon speaks of the derived place:\n%s", notes)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.srcDir), made.ID)); err != nil {
		t.Errorf("the derived place's directory is gone: %v", err)
	}
	if f.m.live[made.ID] == nil {
		t.Error("the derived place is not held any more")
	}
}

func TestSweepRestsADerivedPlaceWhoseSourceIsGone(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// This maker lets go of both places, as a crashed one would have, and the
	// source's directory is gone.
	for _, id := range []string{f.srcID, made.ID} {
		f.m.mu.Lock()
		lp := f.m.live[id]
		delete(f.m.live, id)
		f.m.mu.Unlock()
		if err := lp.lock.Unlock(); err != nil {
			t.Fatal(err)
		}
		lockDir, _ := filepath.EvalSymlinks(f.m.o.LockDir)
		os.Remove(filepath.Join(lockDir, placePrefix+id+".lock"))
	}
	if err := os.RemoveAll(f.srcDir); err != nil {
		t.Fatal(err)
	}
	swept, err := f.m.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range swept {
		if s.ID == made.ID {
			found = true
			if s.Action != sweepKept || !strings.Contains(s.Why, "rests") {
				t.Errorf("sweep of the derived place: %+v, want kept to rest", s)
			}
		}
	}
	if !found {
		t.Fatalf("sweep did not list the derived place: %+v", swept)
	}
	if mf := mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID)); mf.RestingSince.IsZero() {
		t.Error("the derived place does not rest")
	}
}

func TestDeriveHoldsTheWorkOfSiblingRepositories(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	a, b := f.repo(t, "a"), f.repo(t, "b")
	commit(t, f.g, a.Clone, "in-a.txt", "a's commit\n")
	writeFile(t, filepath.Join(b.Clone, "in-b.txt"), "b's untracked\n")
	writeFile(t, filepath.Join(b.Clone, "README"), "b changed\n")
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dmf := mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID))
	for _, tc := range []struct{ repo, file, want string }{
		{"a", "in-a.txt", "a's commit\n"},
		{"b", "in-b.txt", "b's untracked\n"},
		{"b", "README", "b changed\n"},
	} {
		got, err := os.ReadFile(filepath.Join(repoNamed(t, dmf, tc.repo).Clone, tc.file))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s/%s in the derived place = %q, %v; want %q", tc.repo, tc.file, got, err, tc.want)
		}
	}
}

func TestSweepRemovesATemporaryDeriveDirectoryNobodyHolds(t *testing.T) {
	f := newDeriveFixture(t)
	state := filepath.Dir(f.srcDir)
	orphan := filepath.Join(state, deriveTmpPrefix+"dead")
	mkdir(t, orphan)
	writeFile(t, filepath.Join(orphan, "0.bundle"), "left behind")
	live, err := makeDeriveTmp(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); err == nil {
		t.Error("an unheld temporary directory survived the sweep")
	}
	if _, err := os.Stat(live.dir); err != nil {
		t.Errorf("a held temporary directory was removed: %v", err)
	}
	if err := live.remove(); err != nil {
		t.Fatal(err)
	}
}

func TestADeriveThatFailsAfterTheContainerStartedLeavesNothing(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	// The step after the container starts: finding its sleep process.
	f.docker.mu.Lock()
	f.docker.rules = append([]fakeRule{{has: "for p in /proc", exit: 1}}, f.docker.rules...)
	f.docker.mu.Unlock()
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err == nil {
		t.Fatal("Derive succeeded with no sleep process")
	}
	if entries, _ := stateEntries(f.state); len(entries) != 1 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("the state directory holds %v, want the source alone", names)
	}
	if kids, err := f.m.Derived(ctx, f.srcID); err != nil || len(kids) != 0 {
		t.Errorf("Derived of the source = %+v, %v; want none", kids, err)
	}
	for _, name := range []string{"a", "b"} {
		repo := f.repo(t, name).Path
		for _, ref := range strings.Fields(gitRun(t, f.g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/")) {
			if !strings.HasPrefix(ref, "refs/workspace-pin/"+f.srcID+"/") {
				t.Errorf("the failed derive left the pin %s", ref)
			}
		}
	}
	// The derived container was removed, as were its volumes.
	if len(f.docker.find("rm -f -v")) == 0 {
		t.Error("the derived container was not removed")
	}
	f.docker.mu.Lock()
	left := len(f.docker.volumes)
	f.docker.mu.Unlock()
	if want := 1; left != want { // the source's outside overlay
		t.Errorf("volumes left = %d, want only the source's (%d)", left, want)
	}
}

func TestTwoConcurrentDerivesAtTheCapAdmitOne(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.m.o.MaxPlaces = 2 // the source and one derived place
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
			errs <- err
		}()
	}
	var failed, ok int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, agentworkspace.ErrTooManyPlaces):
			failed++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || failed != 1 {
		t.Errorf("%d derives succeeded and %d were refused by the cap, want one of each", ok, failed)
	}
}

func TestTheCapCountsFromManifestsAndTakesNoLockOnAnotherPlace(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.m.o.MaxPlaces = 2
	// A persistent place whose process has exited: a container recorded, no one
	// holding it.
	state := filepath.Dir(f.srcDir)
	gone := filepath.Join(state, "0123456789ab")
	mkdir(t, gone)
	if err := WriteManifest(gone, Manifest{ID: "0123456789ab", Made: true, Persistent: true, ContainerName: placePrefix + "0123456789ab"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); !errors.Is(err, agentworkspace.ErrTooManyPlaces) {
		t.Fatalf("err = %v, want ErrTooManyPlaces with the source and the persistent place held", err)
	}
	if _, err := os.Stat(filepath.Join(gone, lockName)); err == nil {
		t.Error("counting the places made a lock file in another place's directory")
	}
	// A returned derived place that holds work has no container and does not count.
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	f.deriveWork(t)
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Fatalf("a returned place holding work counted against the cap: %v", err)
	}
}

func TestADeriveThatFailsToWriteItsManifestGivesBackTheStateLockBeforeItCleansUp(t *testing.T) {
	f := newDeriveFixture(t)
	oldPlace, oldHook := afterPlaceLock, deriveCleanupHook
	defer func() { afterPlaceLock, deriveCleanupHook = oldPlace, oldHook }()
	afterPlaceLock = func(dir string) { os.Chmod(dir, 0o500) } // the manifest cannot be written
	free := false
	deriveCleanupHook = func() {
		lock, err := LockDir(filepath.Dir(f.srcDir))
		if err == nil {
			free = true
			lock.Unlock()
		}
	}
	_, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{})
	if err == nil {
		t.Fatal("Derive succeeded with an unwritable place directory")
	}
	if !free {
		t.Error("the state directory's lock was still held when the cleanup began")
	}
	for _, e := range func() []os.DirEntry { es, _ := stateEntries(f.state); return es }() {
		if e.Name() != filepath.Base(f.srcDir) {
			os.Chmod(filepath.Join(filepath.Dir(f.srcDir), e.Name()), 0o700)
		}
	}
}

// TestARunManifestLeftByAnotherMakerCountsUntilASweepFreesIt: the cap counts run
// directories from their manifests, whichever process made them.
func TestARunManifestLeftByAnotherMakerCountsUntilASweepFreesIt(t *testing.T) {
	ctx := context.Background()
	f := newDeriveFixture(t)
	f.m.o.MaxPlaces = 2
	state := filepath.Dir(f.srcDir)
	dead := filepath.Join(state, "ab0123456789"[:12])
	mkdir(t, dead)
	if err := WriteManifest(dead, Manifest{ID: filepath.Base(dead), Run: true, DerivedFrom: f.srcID, ImageID: "sha256:" + strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	_, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if !errors.Is(err, agentworkspace.ErrTooManyPlaces) || !strings.Contains(err.Error(), "Sweep") {
		t.Fatalf("err = %v, want ErrTooManyPlaces that suggests a Sweep", err)
	}
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dead); err == nil {
		t.Fatal("the sweep left the run directory")
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Errorf("the slot was not freed: %v", err)
	}
}

// TestAMakeThatCrashedEarlyCountsBecauseItsContainerNameIsRecordedFirst.
func TestAMakeThatCrashedEarlyCountsBecauseItsContainerNameIsRecordedFirst(t *testing.T) {
	f := newDeriveFixture(t)
	f.m.o.MaxPlaces = 2
	state := filepath.Dir(f.srcDir)
	crashed := filepath.Join(state, "00aa11bb22cc")
	mkdir(t, crashed)
	if err := WriteManifest(crashed, Manifest{ID: "00aa11bb22cc", ContainerName: placePrefix + "00aa11bb22cc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{}); !errors.Is(err, agentworkspace.ErrTooManyPlaces) {
		t.Fatalf("err = %v, want the crashed Make to hold its slot", err)
	}
}
