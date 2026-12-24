package checkout

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// dockerFixture is a folder, ws, holding two repositories, a and b, and a
// DockerMaker over the fake docker. The state and lock directories are beside
// ws, under the same temporary root.
type dockerFixture struct {
	g      *Git
	ws     string
	state  string
	docker *fakeDocker
	m      *DockerMaker
}

func newDockerFixture(t *testing.T) *dockerFixture {
	t.Helper()
	return newDockerFixtureOver(t, "a", "b")
}

// newDockerFixtureOver is newDockerFixture over a folder of the repositories
// named, each directly under the location.
func newDockerFixtureOver(t *testing.T, names ...string) *dockerFixture {
	t.Helper()
	g := testGit(t)
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	mkdir(t, ws)
	for _, n := range names {
		newRepo(t, g, filepath.Join(ws, n))
	}
	f := &dockerFixture{g: g, ws: ws, state: filepath.Join(root, "state"), docker: newFakeDocker()}
	m, err := NewDocker(DockerOptions{
		StateDir:     f.state,
		LockDir:      filepath.Join(root, "lock"),
		User:         currentUser(),
		Docker:       f.docker,
		Git:          g,
		ResolveCache: resolveTo(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	return f
}

// makeRequest is a request to make a runc place over loc, from the image
// example/dev:1.
func makeRequest(loc string) agentworkspace.MakeRequest {
	return agentworkspace.MakeRequest{
		Location: loc,
		Image:    "example/dev:1",
		Runtime:  agentworkspace.RuntimeRunc,
		Limits:   agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 256},
	}
}

// stateEntries is the entries of the state directory state except its lock
// file, which every state directory holds once it has been locked.
func stateEntries(state string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(state)
	var out []os.DirEntry
	for _, e := range entries {
		if e.Name() != lockName {
			out = append(out, e)
		}
	}
	return out, err
}

// onlyPlace is the one place directory under the state directory.
func onlyPlace(t *testing.T, state string) string {
	t.Helper()
	entries, err := stateEntries(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("the state directory holds %d entries, want one place", len(entries))
	}
	return filepath.Join(state, entries[0].Name())
}

// mountTargets is the dst of each --mount in a docker command line, in order.
func mountTargets(call string) []string {
	var dsts []string
	fields := strings.Fields(call)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "--mount" {
			continue
		}
		for _, kv := range strings.Split(fields[i+1], ",") {
			if dst, ok := strings.CutPrefix(kv, "dst="); ok {
				dsts = append(dsts, dst)
			}
		}
	}
	return dsts
}

// hookBeforeClone sets beforeClone to fn for the rest of the test.
func hookBeforeClone(t *testing.T, fn func(clone string)) {
	t.Helper()
	beforeClone = fn
	t.Cleanup(func() { beforeClone = func(string) {} })
}

func TestMakeOverAFolderOfTwoRepos(t *testing.T) {
	f := newDockerFixture(t)
	var clones []string
	hookBeforeClone(t, func(clone string) {
		// The manifest names the clone before the clone is made.
		place := filepath.Dir(filepath.Dir(clone))
		mf, err := ReadManifest(place)
		if err != nil {
			t.Errorf("manifest before clone %s: %v", clone, err)
			return
		}
		named := slices.ContainsFunc(mf.Repos, func(r ManifestRepo) bool { return r.Clone == clone })
		if _, serr := os.Stat(clone); !named || serr == nil {
			t.Errorf("clone %s: named in the manifest %v, already on disk %v", clone, named, serr == nil)
		}
		clones = append(clones, clone)
	})

	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	if len(clones) != 2 {
		t.Fatalf("clones made: %d, want 2", len(clones))
	}

	var paths []string
	for _, r := range made.Repos {
		paths = append(paths, r.Path)
		if r.Head == "" || r.Branch != "main" {
			t.Errorf("repo %s: head %q branch %q, want a head on main", r.Path, r.Head, r.Branch)
		}
	}
	if want := []string{"a", "b"}; !slices.Equal(paths, want) {
		t.Errorf("repos = %v, want %v", paths, want)
	}

	// The outside overlay first, then the clones at their host paths, then the
	// object directories, one per repository.
	ws, err := filepath.EvalSymlinks(f.ws)
	if err != nil {
		t.Fatal(err)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	want := []string{ws, filepath.Join(ws, "a"), filepath.Join(ws, "b"), ObjectsMount + "/0", ObjectsMount + "/1"}
	if got := mountTargets(run); !slices.Equal(got, want) {
		t.Errorf("mount targets = %v, want %v", got, want)
	}
	requireCalls(t, f.docker, "volume create", true)

	place := onlyPlace(t, f.state)
	mf, err := ReadManifest(place)
	if err != nil {
		t.Fatal(err)
	}
	if !mf.Made {
		t.Error("manifest is not marked made")
	}
	if mf.SleepPID != 4242 {
		t.Errorf("sleep pid = %d, want 4242", mf.SleepPID)
	}
	if mf.OutsideUpper == "" || mf.ContainerID == "" || mf.ImageID == "" {
		t.Errorf("manifest lacks the outside upper, container id or image id: %+v", mf)
	}
	if made.ID != mf.ID || mf.ContainerName != placePrefix+made.ID {
		t.Errorf("place id %q, manifest id %q, container %q", made.ID, mf.ID, mf.ContainerName)
	}
}

func TestMakeOverASingleRepoHasNoOutsideOverlay(t *testing.T) {
	f := newDockerFixture(t)
	made, err := f.m.Make(context.Background(), makeRequest(filepath.Join(f.ws, "a")))
	if err != nil {
		t.Fatal(err)
	}
	if len(made.Repos) != 1 || made.Repos[0].Path != "." {
		t.Errorf("repos = %+v, want the location itself", made.Repos)
	}
	requireCalls(t, f.docker, "volume create", false)
	if mf, err := ReadManifest(onlyPlace(t, f.state)); err != nil {
		t.Fatal(err)
	} else if mf.OutsideUpper != "" || len(mf.Volumes) != 0 {
		t.Errorf("manifest records an overlay: upper %q, volumes %v", mf.OutsideUpper, mf.Volumes)
	}
}

func TestMakeRefusesALocationInTheStateDirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   func(f *dockerFixture) string
	}{
		{"under the state directory", func(f *dockerFixture) string {
			loc := filepath.Join(f.state, "ws")
			newRepo(t, f.g, loc)
			return loc
		}},
		{"the state directory itself", func(f *dockerFixture) string {
			mkdir(t, f.state)
			return f.state
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDockerFixture(t)
			_, err := f.m.Make(context.Background(), makeRequest(tc.at(f)))
			if err == nil {
				t.Fatal("Make over a location in the state directory succeeded")
			}
			if len(f.docker.calls) != 0 {
				t.Errorf("docker was called before the refusal: %v", f.docker.calls)
			}
		})
	}
}

func TestMakeRefusesARemoteDocker(t *testing.T) {
	f := newDockerFixture(t)
	f.docker.rules = append([]fakeRule{{has: "context inspect", out: "tcp://build.example:2376\n"}}, f.docker.rules...)
	if _, err := f.m.Make(context.Background(), makeRequest(f.ws)); err == nil {
		t.Fatal("Make on a remote docker succeeded")
	}
	requireCalls(t, f.docker, "volume create", false)
	requireCalls(t, f.docker, "run -d", false)
}

func TestMakeUnmakesAPlaceWhoseImageLacksGit(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	f.docker.rules = append([]fakeRule{{has: "command -v git", exit: 1}}, f.docker.rules...)
	_, err := f.m.Make(ctx, makeRequest(f.ws))
	if err == nil || !strings.Contains(err.Error(), "lacks git or sh") {
		t.Fatalf("Make with an image that lacks git: %v", err)
	}
	if entries, rerr := stateEntries(f.state); rerr != nil || len(entries) != 0 {
		t.Errorf("the state directory after the failure: %v (%v), want empty", entries, rerr)
	}
	if left := f.docker.volumesLeft(); len(left) != 0 {
		t.Errorf("overlay volumes left: %v", left)
	}
	requireCalls(t, f.docker, "volume create", true)
	requireCalls(t, f.docker, "volume rm -f", true)
	requireCalls(t, f.docker, "rm -f -v "+fakeContainerID, true)
	for _, repo := range []string{filepath.Join(f.ws, "a"), filepath.Join(f.ws, "b")} {
		if pins := gitRun(t, f.g, repo, "for-each-ref", "refs/workspace-pin/"); pins != "" {
			t.Errorf("pins left in %s: %s", repo, pins)
		}
	}
}

func TestMakeRecordsTheSleepPID(t *testing.T) {
	f := newDockerFixture(t)
	if _, err := f.m.Make(context.Background(), makeRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	if mf, err := ReadManifest(onlyPlace(t, f.state)); err != nil {
		t.Fatal(err)
	} else if mf.SleepPID != 4242 {
		t.Errorf("sleep pid = %d, want 4242", mf.SleepPID)
	}
}

func TestMakeRefusesAPlaceWithoutOneSleep(t *testing.T) {
	for _, out := range []string{"", "4242\n4243\n"} {
		f := newDockerFixture(t)
		f.docker.rules = append([]fakeRule{{has: "for p in /proc", out: out}}, f.docker.rules...)
		if _, err := f.m.Make(context.Background(), makeRequest(f.ws)); err == nil {
			t.Errorf("Make with sleep output %q succeeded", out)
		}
		if entries, _ := stateEntries(f.state); len(entries) != 0 {
			t.Errorf("sleep output %q: the place was left behind", out)
		}
	}
}

func TestMakeRefusesAMissingResumeBranchBeforeAnyClone(t *testing.T) {
	f := newDockerFixture(t)
	cloned := false
	hookBeforeClone(t, func(string) { cloned = true })
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "nope"}}
	_, err := f.m.Make(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("Make resuming a missing branch: %v", err)
	}
	if cloned {
		t.Error("a clone was made before the resume branch was checked")
	}
	requireCalls(t, f.docker, "volume create", false)
	if entries, _ := stateEntries(f.state); len(entries) != 0 {
		t.Errorf("the state directory after the refusal: %d entries, want none", len(entries))
	}
}

// TestMakeRefusesTwoResumeBranchesForOneRepository checks that two From entries
// for one repository refuse Make before any clone, volume or container, even
// when both branches exist.
func TestMakeRefusesTwoResumeBranchesForOneRepository(t *testing.T) {
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	gitRun(t, f.g, a, "branch", "feature")
	gitRun(t, f.g, a, "branch", "other")
	cloned := false
	hookBeforeClone(t, func(string) { cloned = true })
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "feature"}, {Path: "a", Branch: "other"}}
	_, err := f.m.Make(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("Make with two resume branches for a: %v", err)
	}
	if cloned {
		t.Error("a clone was made before the refusal")
	}
	requireCalls(t, f.docker, "volume create", false)
	requireCalls(t, f.docker, "run -d", false)
	if entries, _ := stateEntries(f.state); len(entries) != 0 {
		t.Errorf("the state directory after the refusal: %d entries, want none", len(entries))
	}
}

func TestMakeResumesFromABranch(t *testing.T) {
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	gitRun(t, f.g, a, "branch", "feature")
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "feature"}}
	made, err := f.m.Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var branch string
	for _, r := range made.Repos {
		if r.Path == "a" {
			branch = r.Branch
		}
	}
	if branch != "feature" {
		t.Errorf("repo a starts on %q, want feature", branch)
	}
	if !slices.Contains(made.Notes, "a: starts from feature") {
		t.Errorf("notes = %v, want a note that a starts from feature", made.Notes)
	}
}

// TestSleepScriptOverAFakeProc runs sleepScript over a fake /proc. It prints
// the one sleep whose parent is PID 1, and exits 0 when the last process in the
// listing is not a sleep, which an exit status of 1 would make a failure.
func TestSleepScriptOverAFakeProc(t *testing.T) {
	const sh = "/bin/sh"
	if _, err := os.Stat(sh); err != nil {
		t.Skipf("%s is not available: %v", sh, err)
	}
	type proc struct{ pid, comm, ppid string }
	for _, tc := range []struct {
		name  string
		procs []proc
		want  string
	}{
		{"one sleep under PID 1, the last process not one", []proc{{"4242", "sleep", "1"}, {"4243", "sleep", "4242"}, {"5", "sh", "1"}}, "4242\n"},
		{"no sleep under PID 1", []proc{{"4243", "sleep", "4242"}, {"5", "sh", "1"}}, ""},
		{"two sleeps under PID 1", []proc{{"4242", "sleep", "1"}, {"4243", "sleep", "1"}, {"5", "sh", "1"}}, "4242\n4243\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := t.TempDir()
			for _, p := range tc.procs {
				dir := filepath.Join(fake, p.pid)
				writeFile(t, filepath.Join(dir, "comm"), p.comm+"\n")
				writeFile(t, filepath.Join(dir, "stat"), fmt.Sprintf("%s (%s) S %s 0 0 0\n", p.pid, p.comm, p.ppid))
			}
			script := strings.ReplaceAll(sleepScript, "/proc", fake)
			out, err := exec.Command(sh, "-c", script).Output()
			if err != nil {
				t.Fatalf("sleepScript over %s: %v", fake, err)
			}
			if string(out) != tc.want {
				t.Errorf("sleepScript printed %q, want %q", out, tc.want)
			}
		})
	}
}

// TestMakeGivesAZeroRequestTheDefaults checks that a request naming no runtime
// or limit runs its place as runsc with 2 CPUs, 4 GiB of memory and 1024
// processes: in the docker command the fake is given, and in the manifest.
func TestMakeGivesAZeroRequestTheDefaults(t *testing.T) {
	f := newDockerFixture(t)
	req := agentworkspace.MakeRequest{Location: f.ws, Image: "example/dev:1"}
	if _, err := f.m.Make(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	for _, want := range []string{
		"--runtime runsc",
		"--cpus 2 ",
		"--memory 4294967296 ",
		"--pids-limit 1024 ",
	} {
		if !strings.Contains(run+" ", want) {
			t.Errorf("run command %q lacks %q", run, want)
		}
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if mf.Runtime != agentworkspace.RuntimeRunsc || mf.Limits != (agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 4 << 30, PIDs: 1024}) {
		t.Errorf("manifest runtime %q limits %+v, want runsc with the defaults", mf.Runtime, mf.Limits)
	}
}

// TestNewDockerChecksUserRuntimeAndLimits checks the user NewDocker takes: a
// root uid or gid is refused, named or not, and a user that is not uid:gid in
// decimal. It checks the runtime and limits it takes as defaults, and refuses a
// runtime that is not one of the three and a negative limit.
func TestNewDockerChecksUserRuntimeAndLimits(t *testing.T) {
	for _, user := range []string{"0:1000", "1000:0", "0:0", "root", "1000", "+1000:1000", "1000:1000:1", ""} {
		if err := checkUser(user); err == nil {
			t.Errorf("checkUser(%q) = nil, want a refusal", user)
		}
	}
	if err := checkUser("1000:1000"); err != nil {
		t.Errorf("checkUser(1000:1000) = %v", err)
	}
	g := testGit(t)
	opts := func() DockerOptions {
		return DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), User: currentUser(), Docker: newFakeDocker(), Git: g}
	}
	m, err := NewDocker(opts())
	if err != nil {
		t.Fatal(err)
	}
	if m.o.Runtime != agentworkspace.RuntimeRunsc || m.o.Limits != defaultLimits {
		t.Errorf("defaults: runtime %q limits %+v", m.o.Runtime, m.o.Limits)
	}
	root := opts()
	root.User = "0:0"
	if _, err := NewDocker(root); err == nil {
		t.Error("NewDocker with user 0:0 succeeded")
	}
	runtime := opts()
	runtime.Runtime = "docker"
	if _, err := NewDocker(runtime); err == nil {
		t.Error("NewDocker with runtime docker succeeded")
	}
	limits := opts()
	limits.Limits = agentworkspace.MakeLimits{CPUs: -1}
	if _, err := NewDocker(limits); err == nil {
		t.Error("NewDocker with negative CPUs succeeded")
	}
}

// TestMaxLimitsAreCeilings: a default over a ceiling stops NewDocker, naming the
// limit; a ceiling of zero is none; a request asking for more than a ceiling is
// refused, naming the limit, before anything is written; and a request equal to
// a ceiling is made.
func TestMaxLimitsAreCeilings(t *testing.T) {
	g := testGit(t)
	newMaker := func(t *testing.T, lim, ceil agentworkspace.MakeLimits) (*DockerMaker, *fakeDocker, string, string) {
		t.Helper()
		root := t.TempDir()
		ws := filepath.Join(root, "ws")
		mkdir(t, ws)
		newRepo(t, g, filepath.Join(ws, "a"))
		newRepo(t, g, filepath.Join(ws, "b"))
		d := newFakeDocker()
		m, err := NewDocker(DockerOptions{
			StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock"),
			User: currentUser(), Docker: d, Git: g, Limits: lim, MaxLimits: ceil,
		})
		if err != nil {
			t.Fatal(err)
		}
		return m, d, ws, filepath.Join(root, "state")
	}

	for _, c := range []struct {
		name string
		ceil agentworkspace.MakeLimits
		want string
	}{
		{"a cpus ceiling under the default", agentworkspace.MakeLimits{CPUs: 1}, "limit cpus 2 is over the ceiling 1"},
		{"a memory ceiling under the default", agentworkspace.MakeLimits{MemoryBytes: 1 << 30}, "limit memory_bytes"},
		{"a pids ceiling under the default", agentworkspace.MakeLimits{PIDs: 512}, "limit pids 1024 is over the ceiling 512"},
		{"a negative ceiling", agentworkspace.MakeLimits{CPUs: -1}, "ceilings cpus -1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			_, err := NewDocker(DockerOptions{
				StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock"),
				User: currentUser(), Docker: newFakeDocker(), Git: g, MaxLimits: c.ceil,
			})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("NewDocker = %v, want an error containing %q", err, c.want)
			}
		})
	}

	t.Run("a request over a ceiling is refused before anything is written", func(t *testing.T) {
		m, d, ws, state := newMaker(t, agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 128}, agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 255})
		_, err := m.Make(context.Background(), makeRequest(ws))
		if err == nil || !strings.Contains(err.Error(), "limit pids 256 is over the ceiling 255") {
			t.Fatalf("Make = %v, want the pids ceiling named", err)
		}
		if entries, _ := stateEntries(state); len(entries) != 0 {
			t.Errorf("the state directory holds %v, want nothing", entries)
		}
		requireCalls(t, d, "run -d --init", false)
	})
	t.Run("a request equal to its ceilings is made", func(t *testing.T) {
		m, _, ws, _ := newMaker(t, agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 256}, agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 256})
		made, err := m.Make(context.Background(), makeRequest(ws))
		if err != nil {
			t.Fatalf("Make at the ceilings = %v", err)
		}
		if _, err := m.Abandon(context.Background(), made.ID); err != nil {
			t.Errorf("Abandon = %v", err)
		}
	})
	t.Run("a request that asks for none takes the default, under its ceiling", func(t *testing.T) {
		m, _, ws, _ := newMaker(t, agentworkspace.MakeLimits{}, agentworkspace.MakeLimits{PIDs: 1024})
		req := makeRequest(ws)
		req.Limits = agentworkspace.MakeLimits{}
		made, err := m.Make(context.Background(), req)
		if err != nil {
			t.Fatalf("Make with no limits = %v, want the default made", err)
		}
		if _, err := m.Abandon(context.Background(), made.ID); err != nil {
			t.Errorf("Abandon = %v", err)
		}
	})
}

// TestMakeStoresTheStartTreeWithANestedClonesHead makes a place over a folder
// whose repository a holds a submodule checked out one commit ahead of the
// commit a records. The start tree in the manifest must be the tree the place
// shows, with the submodule's head at its path, not the recorded commit.
func TestMakeStoresTheStartTreeWithANestedClonesHead(t *testing.T) {
	f := newDockerFixture(t)
	ctx := context.Background()
	a := filepath.Join(f.ws, "a")
	sub := filepath.Join(t.TempDir(), "lib")
	newRepo(t, f.g, sub)
	gitRun(t, f.g, a, "-c", "protocol.file.allow=always", "submodule", "add", sub, "lib")
	gitRun(t, f.g, a, "commit", "--quiet", "-m", "add lib")
	lib := filepath.Join(a, "lib")
	gitRun(t, f.g, lib, "config", "user.name", "Test")
	gitRun(t, f.g, lib, "config", "user.email", "test@example.com")
	commitHead(t, f.g, lib, "more.txt", "y")
	libHead := gitRun(t, f.g, lib, "rev-parse", "HEAD")

	if _, err := f.m.Make(ctx, makeRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	var clone, stored, libStart string
	var objects []string
	for _, r := range mf.Repos {
		switch filepath.Base(r.Path) {
		case "a":
			clone, stored, objects = r.Clone, r.StartTree, r.Objects
		case "lib":
			libStart = r.StartHead
		}
	}
	if clone == "" || libStart == "" {
		t.Fatalf("manifest repos %+v: want a and lib", mf.Repos)
	}
	if libStart != libHead {
		t.Errorf("lib starts at %s, want its checkout's head %s", libStart, libHead)
	}
	// Host git in the clone reads the host's objects, not the place's paths.
	var want, plain string
	if err := WithHostObjects(clone, objects, func() (err error) {
		if want, err = TreeOfWith(ctx, f.g, clone, map[string]string{"lib": libHead}); err != nil {
			return err
		}
		plain, err = TreeOf(ctx, f.g, clone)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored != want {
		t.Errorf("start tree of a = %s, want %s: the nested clone's head at lib", stored, want)
	}
	if plain == stored {
		t.Errorf("plain TreeOf = %s: the test needs it to differ from the stored start tree", plain)
	}
}

// makerIn is a DockerMaker over the fake docker d, its state and lock
// directories under root, running as this process's user.
func makerIn(t *testing.T, g *Git, root string, d *fakeDocker) *DockerMaker {
	t.Helper()
	m, err := NewDocker(DockerOptions{
		StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock"),
		User: currentUser(), Docker: d, Git: g,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestMakeNeverMakesADirectoryThroughALink makes a place over a repository a
// whose resume branch commits vendor as a link to a directory outside the
// location, while the person's tree holds a nested repository at vendor/x. Make
// must not make anything through the link: the directory outside stays empty,
// the nested repository is left out of the place with a note, and no mount is
// made at its path.
func TestMakeNeverMakesADirectoryThroughALink(t *testing.T) {
	ctx := context.Background()
	g := testGit(t)
	root := t.TempDir()
	a := filepath.Join(root, "a")
	newRepo(t, g, a)
	newRepo(t, g, filepath.Join(a, "vendor", "x"))
	outside := filepath.Join(root, "outside")
	mkdir(t, outside)

	// A commit on feature that adds vendor as a link to outside, built in a
	// temporary index so a's own worktree is left as it is.
	target := filepath.Join(root, "target.txt")
	writeFile(t, target, outside)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(root, "index")}
	git := func(args ...string) string {
		t.Helper()
		out, err := gitTextWith(ctx, g, a, env, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	blob := git("hash-object", "-w", target)
	git("read-tree", "HEAD")
	git("update-index", "--add", "--cacheinfo", "120000,"+blob+",vendor")
	tree := git("write-tree")
	commit := gitRun(t, g, a, "commit-tree", tree, "-p", "HEAD", "-m", "vendor as a link")
	gitRun(t, g, a, "update-ref", "refs/heads/feature", commit)

	f := newFakeDocker()
	req := makeRequest(a)
	req.From = []agentworkspace.ResumeFrom{{Path: ".", Branch: "feature"}}
	made, err := makerIn(t, g, root, f).Make(ctx, req)
	if err != nil {
		t.Fatalf("Make over a start with a link in the way: %v", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("the directory outside the place after Make: %v (%v), want empty", entries, err)
	}
	if !slices.ContainsFunc(made.Notes, func(n string) bool {
		return strings.Contains(n, "vendor/x") && strings.Contains(n, "not in the place")
	}) {
		t.Errorf("notes = %v, want a note that vendor/x is not in the place", made.Notes)
	}
	for _, r := range made.Repos {
		if r.Path == "vendor/x" && r.Unclonable == "" {
			t.Errorf("repo vendor/x is not reported as left out: %+v", r)
		}
	}
	run := requireCalls(t, f, "run -d --init", true)[0]
	if slices.ContainsFunc(mountTargets(run), func(d string) bool { return strings.HasSuffix(d, "/vendor/x") }) {
		t.Errorf("a mount was made at vendor/x: %s", run)
	}
}

// cloneOf is the clone the place in state made of the repository whose base
// name is name.
func cloneOf(t *testing.T, state, name string) string {
	t.Helper()
	mf, err := ReadManifest(onlyPlace(t, state))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range mf.Repos {
		if filepath.Base(r.Path) == name {
			return r.Clone
		}
	}
	t.Fatalf("the manifest has no clone of %s: %+v", name, mf.Repos)
	return ""
}

// TestMakeExcludesWhatItCopiesAndOverlaysInTheClone resumes from a branch with
// no .gitignore, while the person's tree ignores .env and build/. The clone
// copies .env and makes build/ as a mount point, so both are ignored in the
// clone through its exclude file alone: git check-ignore names them, and an
// add -A in the clone stages neither.
func TestMakeExcludesWhatItCopiesAndOverlaysInTheClone(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	gitRun(t, f.g, a, "branch", "feature")
	commit(t, f.g, a, ".gitignore", ".env\nbuild/\n")
	writeFile(t, filepath.Join(a, ".env"), "SECRET=1\n")
	writeFile(t, filepath.Join(a, "build", "out.txt"), "built\n")
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "feature"}}
	if _, err := f.m.Make(ctx, req); err != nil {
		t.Fatal(err)
	}
	clone := cloneOf(t, f.state, "a")
	for _, p := range []string{".env", "build"} {
		if _, err := f.g.Run(ctx, clone, "check-ignore", "-q", p); err != nil {
			t.Errorf("git check-ignore %s in the clone: %v; want it excluded", p, err)
		}
	}
	gitRun(t, f.g, clone, "add", "-A")
	if staged := gitRun(t, f.g, clone, "diff", "--cached", "--name-only"); strings.Contains(staged, ".env") || strings.Contains(staged, "build/") {
		t.Errorf("add -A in the clone staged %q; want neither .env nor build/", staged)
	}
}

// TestMakeSkipsWhatTheStartTracks resumes from a branch that tracks .env, which
// the person's tree ignores, and a file cfg and a file build where the person's
// tree holds an ignored file under a directory of that name. Make must not
// fail: the start's .env is kept, with a note, the ignored file under cfg is
// not copied and the ignored directory build is not overlaid, each with a note.
func TestMakeSkipsWhatTheStartTracks(t *testing.T) {
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	gitRun(t, f.g, a, "branch", "feature")
	gitRun(t, f.g, a, "checkout", "--quiet", "feature")
	commit(t, f.g, a, ".env", "branch\n")
	commit(t, f.g, a, "cfg", "a file on the start\n")
	commit(t, f.g, a, "build", "a file on the start\n")
	gitRun(t, f.g, a, "checkout", "--quiet", "main")
	commit(t, f.g, a, ".gitignore", ".env\ncfg/local.yml\nbuild/\n")
	writeFile(t, filepath.Join(a, ".env"), "person\n")
	writeFile(t, filepath.Join(a, "cfg", "local.yml"), "person\n")
	writeFile(t, filepath.Join(a, "build", "out.txt"), "person\n")

	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "feature"}}
	made, err := f.m.Make(context.Background(), req)
	if err != nil {
		t.Fatalf("Make over a start that tracks what the person ignores: %v", err)
	}
	for _, want := range []string{
		"a/.env: tracked on the resume branch, not copied",
		"a/cfg/local.yml: a/cfg is a file or link in the place's start, so it is not copied",
		"a/build: a/build is a file or link in the place's start, so it is not overlaid",
	} {
		if !slices.ContainsFunc(made.Notes, func(n string) bool { return strings.Contains(n, want) }) {
			t.Errorf("notes = %v, want one with %q", made.Notes, want)
		}
	}
	got, err := os.ReadFile(filepath.Join(cloneOf(t, f.state, "a"), ".env"))
	if err != nil || string(got) != "branch\n" {
		t.Errorf("the clone's .env = %q, %v; want the start's content", got, err)
	}
}

// TestMakeLeavesOutWhatLooksSecret makes a place over a repository that ignores
// secret-looking files at its root, beside an untracked file, alone in a
// directory, in a directory of that kind, and in one that is ignored itself.
// With LooksSecret the first are left out, each with one note, and what lies
// beside them stays; without it all are in the place.
func TestMakeLeavesOutWhatLooksSecret(t *testing.T) {
	files := []string{".env", "u/.env", "u/new.txt", "config/.env", "config/settings.local", "config/deep/.env",
		"keys/a.local", "secrets/k", "node_modules/p/.env"}
	for _, tc := range []struct {
		name                  string
		looks                 func(string) bool
		copied, gone, mounted []string
		notes                 []string
	}{
		{"nil", nil, []string{".env", "u/.env", "u/new.txt"}, nil, []string{"config", "keys", "node_modules", "secrets"}, nil},
		{"set", func(p string) bool { return slices.Contains([]string{".env", "secrets", "keys"}, filepath.Base(p)) },
			[]string{"u/new.txt", "config/settings.local"}, []string{".env", "u/.env", "config/.env", "config/deep/.env", "keys/a.local", "secrets"},
			[]string{"node_modules"}, []string{".env", "config/.env", "config/deep/.env", "keys", "secrets", "u/.env"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDockerFixtureOver(t, "a")
			f.m.o.LooksSecret = tc.looks
			a := filepath.Join(f.ws, "a")
			commit(t, f.g, a, ".gitignore", ".env\n*.local\nsecrets/\nnode_modules/\n")
			for _, p := range files {
				writeFile(t, filepath.Join(a, p), "x\n")
			}
			made, err := f.m.Make(context.Background(), makeRequest(a))
			if err != nil {
				t.Fatal(err)
			}
			clone := cloneOf(t, f.state, "a")
			for _, p := range tc.copied {
				if _, err := os.Stat(filepath.Join(clone, p)); err != nil {
					t.Errorf("%s: %v; want it in the clone", p, err)
				}
			}
			for _, p := range tc.gone {
				if _, err := os.Lstat(filepath.Join(clone, p)); !os.IsNotExist(err) {
					t.Errorf("%s in the clone: %v; want it left out", p, err)
				}
			}
			loc, err := filepath.EvalSymlinks(a)
			if err != nil {
				t.Fatal(err)
			}
			var mounted, notes []string
			for _, m := range made.Place.Files.Mounts {
				if rel, ok := strings.CutPrefix(m.Path, loc+"/"); ok && !strings.Contains(rel, "/") {
					mounted = append(mounted, rel)
				} else if ok && tc.looks != nil {
					t.Errorf("%s is mounted", rel)
				}
			}
			for _, n := range made.Notes {
				if p, ok := strings.CutSuffix(n, " is not in the place: it looks like a secret"); ok {
					notes = append(notes, p)
				}
			}
			slices.Sort(mounted)
			if slices.Sort(notes); !slices.Equal(mounted, tc.mounted) || !slices.Equal(notes, tc.notes) {
				t.Errorf("mounted %v, want %v; notes %v, want %v", mounted, tc.mounted, notes, tc.notes)
			}
		})
	}
}

// TestMakePlaceTellsOverlaysFromClones makes a place over a folder with an
// outside overlay, and an ignored directory build/ in repository a, and checks
// the place statement's mounts: the outside overlay and build/ are overlays,
// the clones stay read-write projects, each object directory is read-only and a
// cache, and /tmp and the home are read-write tmp mounts.
func TestMakePlaceTellsOverlaysFromClones(t *testing.T) {
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	commit(t, f.g, a, ".gitignore", "build/\n")
	writeFile(t, filepath.Join(a, "build", "out.txt"), "built\n")
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	ws, err := filepath.EvalSymlinks(f.ws)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		ws:                              "overlay/project",
		filepath.Join(ws, "a"):          "rw/project",
		filepath.Join(ws, "b"):          "rw/project",
		filepath.Join(ws, "a", "build"): "overlay/project",
		ObjectsMount + "/0":             "ro/cache",
		ObjectsMount + "/1":             "ro/cache",
		"/tmp":                          "rw/tmp",
		"/home/agent":                   "rw/tmp",
	}
	got := map[string]string{}
	for _, m := range made.Place.Files.Mounts {
		got[m.Path] = string(m.Access) + "/" + string(m.Role)
	}
	if !maps.Equal(got, want) {
		t.Errorf("place mounts = %v, want %v", got, want)
	}
}

// TestMakeRefusesWhatItCannotServe checks the refusals Make makes before any
// place is made: an ecosystem the maker's config does not name, an empty image, a
// workdir and a location that are not directories. Each leaves no docker command
// and no state directory.
func TestMakeRefusesWhatItCannotServe(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(f *dockerFixture) agentworkspace.MakeRequest
		want string
	}{
		{"an ecosystem the config does not name", func(f *dockerFixture) agentworkspace.MakeRequest {
			r := makeRequest(f.ws)
			r.Ecosystems = []string{"go"}
			return r
		}, `checkout: ecosystem "go" is not in the maker's config`},
		{"no image", func(f *dockerFixture) agentworkspace.MakeRequest {
			r := makeRequest(f.ws)
			r.Image = ""
			return r
		}, "the request names no image"},
		{"a workdir that is missing", func(f *dockerFixture) agentworkspace.MakeRequest {
			r := makeRequest(f.ws)
			r.Workdir = "missing"
			return r
		}, "is not a directory of the location"},
		{"a workdir that is a file", func(f *dockerFixture) agentworkspace.MakeRequest {
			r := makeRequest(f.ws)
			r.Workdir = "top.txt"
			return r
		}, "is not a directory of the location"},
		{"a location that is a file", func(f *dockerFixture) agentworkspace.MakeRequest {
			return makeRequest(filepath.Join(f.ws, "top.txt"))
		}, "is not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDockerFixture(t)
			writeFile(t, filepath.Join(f.ws, "top.txt"), "x\n")
			_, err := f.m.Make(context.Background(), tc.req(f))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Make: %v, want a refusal containing %q", err, tc.want)
			}
			if len(f.docker.calls) != 0 {
				t.Errorf("docker was called for a refused request: %v", f.docker.calls)
			}
			if _, serr := os.Stat(f.state); !os.IsNotExist(serr) {
				t.Errorf("the state directory was made for a refused request: %v", serr)
			}
		})
	}
}

// TestNewDockerRefusesAnotherUID checks that the user a place runs as must be
// this process's uid: the clones are its files, so another uid could not write
// them. The process's own uid is accepted.
func TestNewDockerRefusesAnotherUID(t *testing.T) {
	g := testGit(t)
	other := fmt.Sprintf("%d:%d", os.Getuid()+1, os.Getgid())
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), User: other, Docker: newFakeDocker(), Git: g}); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Errorf("NewDocker with user %s: %v, want a refusal naming the uid", other, err)
	}
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), User: currentUser(), Docker: newFakeDocker(), Git: g}); err != nil {
		t.Errorf("NewDocker with this process's user: %v", err)
	}
}

// TestMakeMatchesANestedRepoLiterally checks that a nested repository whose path
// holds a glob character is matched as its own name. Here lib* is an untracked
// nested repository, and the repository's index holds a gitlink libX, which the
// pattern lib* would match. The clone's start tree must be the plain tree, with
// no gitlink at lib*.
func TestMakeMatchesANestedRepoLiterally(t *testing.T) {
	ctx := context.Background()
	f := newDockerFixture(t)
	a := filepath.Join(f.ws, "a")
	head := gitRun(t, f.g, a, "rev-parse", "HEAD")
	gitRun(t, f.g, a, "update-index", "--add", "--cacheinfo", "160000,"+head+",libX")
	gitRun(t, f.g, a, "commit", "--quiet", "-m", "a gitlink")
	newRepo(t, f.g, filepath.Join(a, "lib*"))
	if _, err := f.m.Make(ctx, makeRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	var ar ManifestRepo
	for _, r := range mf.Repos {
		if filepath.Base(r.Path) == "a" {
			ar = r
		}
	}
	if ar.Clone == "" {
		t.Fatalf("manifest repos %+v: want a", mf.Repos)
	}
	// Host git in the clone reads the host's objects, not the place's paths.
	var want string
	if err := WithHostObjects(ar.Clone, ar.Objects, func() (err error) {
		want, err = TreeOf(ctx, f.g, ar.Clone)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range mf.Repos {
		if filepath.Base(r.Path) == "a" && r.StartTree != want {
			t.Errorf("start tree of a = %s, want the plain tree %s: the glob lib* matched libX", r.StartTree, want)
		}
	}
}

// TestMakeGivesThePlaceAWritableTmpAndHome checks that the docker command runs
// the place with a 1 GiB /tmp and a 512 MiB home, both 1777 and exec, and with
// HOME set to the home; that the manifest records both mounts; and that a HOME
// the caller's DockerOptions.Env names is the one the place runs with.
func TestMakeGivesThePlaceAWritableTmpAndHome(t *testing.T) {
	f := newDockerFixture(t)
	if _, err := f.m.Make(context.Background(), makeRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	for _, want := range []string{
		"--tmpfs /tmp:exec,mode=1777,size=1073741824 ",
		"--tmpfs /home/agent:exec,mode=1777,size=536870912 ",
		"-e HOME=/home/agent ",
	} {
		if !strings.Contains(run+" ", want) {
			t.Errorf("run command lacks %q: %s", want, run)
		}
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	want := []Tmpfs{
		{Target: "/tmp", Size: 1 << 30, Mode: os.ModeSticky | 0o777},
		{Target: "/home/agent", Size: 512 << 20, Mode: os.ModeSticky | 0o777},
	}
	if !slices.Equal(mf.Tmpfs, want) {
		t.Errorf("manifest tmpfs = %+v, want %+v", mf.Tmpfs, want)
	}

	// A HOME the caller names is kept, and no other HOME is added.
	g := f.g
	m, err := NewDocker(DockerOptions{
		StateDir: t.TempDir(), LockDir: t.TempDir(), User: currentUser(),
		Env: []string{"HOME=/work/home"}, Docker: newFakeDocker(), Git: g,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := placeEnv(m.o.Env); !slices.Equal(got, []string{"HOME=/work/home"}) {
		t.Errorf("placeEnv with the caller's HOME = %v, want the caller's alone", got)
	}
	if got := placeEnv(nil); !slices.Equal(got, []string{"HOME=/home/agent"}) {
		t.Errorf("placeEnv with no entries = %v, want HOME=/home/agent", got)
	}
}

// currentUser is this process's uid:gid, the user a place may run as here.
func currentUser() string {
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
}

func TestNewDockerRefusesARelativeDirectory(t *testing.T) {
	g := testGit(t)
	if _, err := NewDocker(DockerOptions{StateDir: "state", LockDir: t.TempDir(), Docker: newFakeDocker(), Git: g}); err == nil {
		t.Error("NewDocker with a relative state directory succeeded")
	}
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), MaxBundle: -1, Docker: newFakeDocker(), Git: g}); err == nil {
		t.Error("NewDocker with a negative max bundle succeeded")
	}
}
