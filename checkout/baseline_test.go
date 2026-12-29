package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// newBaselineFixture is a derive fixture over a place with the go ecosystem, whose
// module cache is a host directory and whose build cache is per-place.
func newBaselineFixture(t *testing.T, prep func(ws string)) *deriveFixture {
	t.Helper()
	f := newDockerFixture(t)
	if prep != nil {
		prep(f.ws)
	}
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	state, err := resolvedDir(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ld := &localDocker{sweepDocker: newSweepDocker(&packDocker{fakeDocker: f.docker}), t: t, state: state}
	f.m = cacheMakerIn(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), ld, resolveTo(map[string]string{"mod": mod, "build": build}))
	made, err := f.m.Make(context.Background(), goRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	df := &deriveFixture{dockerFixture: f, ld: ld, srcID: made.ID, srcDir: filepath.Join(state, made.ID)}
	// The build writes a file into each per-place cache it is given.
	ld.build = func(_ context.Context, mounts map[string]buildMount) ([]int, string, error) {
		for _, m := range mounts {
			if !m.readOnly && !m.volume && strings.Contains(m.src, string(filepath.Separator)+baselinesDir+string(filepath.Separator)) && strings.Contains(m.src, string(filepath.Separator)+cachesDir+string(filepath.Separator)) {
				if err := os.WriteFile(filepath.Join(m.src, "built.txt"), []byte("from the baseline\n"), 0o600); err != nil {
					return nil, "", err
				}
			}
		}
		return []int{0, 0}, "built\n", nil
	}
	return df
}

var twoCommands = &agentworkspace.Baseline{Build: []agentworkspace.PlanCommand{cmd("go", "build", "./..."), cmd("go", "test", "-run", "X", "./...")}}

func baselineDirs(t *testing.T, f *deriveFixture) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(filepath.Dir(f.srcDir), baselinesDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestBaselineKeyChangesWithEachInput(t *testing.T) {
	base := baselineKeyInput{
		Repos:      []baselineKeyRepo{{Path: "/w/a", Tree: strings.Repeat("a", 40)}},
		Image:      "sha256:1",
		Runtime:    "runc",
		User:       "1000:1000",
		Ecosystems: []string{"go"},
		Build:      canonicalCommands([]agentworkspace.PlanCommand{{Argv: []string{"go", "build"}, Dir: "svc", Env: map[string]string{"A": "b", "B": "c"}}}),
	}
	key := baselineKey(base)
	if again := baselineKey(base); again != key || len(key) != 64 {
		t.Fatalf("key = %q, again %q", key, again)
	}
	changes := map[string]func(*baselineKeyInput){
		"repo path":  func(i *baselineKeyInput) { i.Repos = []baselineKeyRepo{{Path: "/w/b", Tree: i.Repos[0].Tree}} },
		"pin tree":   func(i *baselineKeyInput) { i.Repos = []baselineKeyRepo{{Path: "/w/a", Tree: strings.Repeat("b", 40)}} },
		"image":      func(i *baselineKeyInput) { i.Image = "sha256:2" },
		"runtime":    func(i *baselineKeyInput) { i.Runtime = "runsc" },
		"user":       func(i *baselineKeyInput) { i.User = "1001:1001" },
		"ecosystems": func(i *baselineKeyInput) { i.Ecosystems = []string{"go", "node"} },
		"build": func(i *baselineKeyInput) {
			i.Build = canonicalCommands([]agentworkspace.PlanCommand{cmd("go", "test")})
		},
		"dir": func(i *baselineKeyInput) {
			i.Build = canonicalCommands([]agentworkspace.PlanCommand{{Argv: []string{"go", "build"}, Dir: "", Env: map[string]string{"A": "b", "B": "c"}}})
		},
		"env": func(i *baselineKeyInput) {
			i.Build = canonicalCommands([]agentworkspace.PlanCommand{{Argv: []string{"go", "build"}, Dir: "svc", Env: map[string]string{"A": "x", "B": "c"}}})
		},
	}
	for name, change := range changes {
		in := base
		change(&in)
		if baselineKey(in) == key {
			t.Errorf("the key does not change with the %s", name)
		}
	}
}

func TestTheBaselineKeyChangesWithThePATHTheCommandsRunWith(t *testing.T) {
	in := baselineKeyInput{Image: "sha256:1", Build: canonicalCommands(twoCommands.Build), Path: fixedPATH}
	old := baselineKey(in)
	in.Path = "/usr/local/go/bin:" + fixedPATH
	if baselineKey(in) == old {
		t.Error("the key does not change with the PATH")
	}
}

func TestTheBaselineScriptRunsTheCommandsWithTheImagePATH(t *testing.T) {
	f := newBaselineFixture(t, nil)
	mustUpdate(t, f.srcDir, func(m *Manifest) { m.ImagePath = "/usr/local/go/bin:/usr/bin" })
	if _, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.ld.lastBuild, "PATH='/usr/local/go/bin:/usr/bin'; export PATH") {
		t.Errorf("the build's script does not set the image's PATH: %s", f.ld.lastBuild)
	}
	if strings.Contains(f.ld.lastBuild, "PATH='"+fixedPATH+"'") {
		t.Errorf("the build's script sets the fixed PATH: %s", f.ld.lastBuild)
	}
}

func TestTheBaselineScriptRunsTheCommandsWithTheMakersPATHWhenItNamesOne(t *testing.T) {
	f := newBaselineFixture(t, nil)
	mustUpdate(t, f.srcDir, func(m *Manifest) { m.ImagePath = "/usr/local/go/bin:/usr/bin" })
	f.m.o.Env = append(slices.Clone(f.m.o.Env), "PATH=/opt/tools/bin:/usr/bin")
	if _, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.ld.lastBuild, "PATH='/opt/tools/bin:/usr/bin'; export PATH") || strings.Contains(f.ld.lastBuild, "/usr/local/go/bin") {
		t.Errorf("the build's script does not set the maker's PATH: %s", f.ld.lastBuild)
	}
}

func TestDeriveWithABaselineBuildsOnceAndLaysItUnderThePerPlaceCaches(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
	if f.ld.builds != 1 {
		t.Errorf("builds = %d, want the one baseline built once", f.ld.builds)
	}
	dirs := baselineDirs(t, f)
	if len(dirs) != 1 {
		t.Fatalf("baseline directories = %v", dirs)
	}
	bdir := filepath.Join(filepath.Dir(f.srcDir), baselinesDir, dirs[0])
	dmf := mustManifest(t, filepath.Join(filepath.Dir(f.srcDir), made.ID))
	if dmf.BaselineKey != dirs[0] {
		t.Errorf("manifest baseline key = %q, want %q", dmf.BaselineKey, dirs[0])
	}
	for _, name := range []string{"done", "result.json", "build.out"} {
		if _, err := os.Stat(filepath.Join(bdir, name)); err != nil {
			t.Errorf("the baseline lacks %s: %v", name, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(bdir, cachesDir, "go-build", "built.txt")); err != nil || !strings.Contains(string(got), "baseline") {
		t.Errorf("the baseline's build cache = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(bdir, "tree")); err == nil {
		t.Error("the build's tree was not removed")
	}

	// The build: no network, the baseline's cache read-write, the tree at the
	// repository's path, the status directory.
	build := f.ld.lastBuild
	if !strings.Contains(build, "--network none") {
		t.Errorf("the build has a network: %s", build)
	}
	if !strings.Contains(build, "src="+filepath.Join(bdir, cachesDir, "go-build")+",dst=") || strings.Contains(build, "src="+filepath.Join(bdir, cachesDir, "go-build")+",dst=/home/agent/.cache/go-build,readonly") {
		t.Errorf("the build does not mount the baseline's cache read-write: %s", build)
	}

	// The derived place: its build cache is an overlay volume over the baseline's
	// directory, with no metacopy, and its upper and work under its own directory.
	creates := f.docker.find("volume create")
	var found string
	for _, c := range creates {
		if strings.Contains(c, "lowerdir="+filepath.Join(bdir, cachesDir, "go-build")) && strings.Contains(c, made.ID) {
			found = c
		}
	}
	if found == "" {
		t.Fatalf("no overlay over the baseline's build cache among %v", creates)
	}
	if strings.Contains(found, "metacopy") || !strings.Contains(found, "upperdir="+filepath.Join(filepath.Dir(f.srcDir), made.ID, overlaysDir)) {
		t.Errorf("the cache overlay is %s", found)
	}
	runs := f.docker.find("--name agentworkspace-checkout-" + made.ID)
	if len(runs) != 1 || !strings.Contains(runs[0], "type=volume,src=agentworkspace-checkout-"+made.ID+"-ov-2,dst=") {
		t.Errorf("the derived container does not mount its cache volume: %v", runs)
	}
	// The source's own build cache directory is not the derived place's.
	if got := mustManifest(t, f.srcDir); got.BaselineKey != "" {
		t.Errorf("the source names a baseline: %q", got.BaselineKey)
	}
}

func TestTwoDerivesAskingForOneBaselineBuildItOnce(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	f.m.o.MaxPlaces = 8
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if f.ld.builds != 1 {
		t.Errorf("builds = %d, want 1", f.ld.builds)
	}
}

func TestANonZeroBaselineCommandKeepsTheBaselineAndSaysSo(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	prev := f.ld.build
	f.ld.build = func(ctx context.Context, m map[string]buildMount) ([]int, string, error) {
		_, out, err := prev(ctx, m)
		return []int{0, 3}, out, err
	}
	b := &agentworkspace.Baseline{Build: []agentworkspace.PlanCommand{cmd("a"), cmd("b"), cmd("c")}}
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: b})
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(made.Notes, "\n"); !strings.Contains(notes, "command 2 exited 3") || !strings.Contains(notes, "1 commands did not run") {
		t.Errorf("notes = %q, want the exit status and the command not run", made.Notes)
	}
	dirs := baselineDirs(t, f)
	res, ok := readBaseline(filepath.Join(filepath.Dir(f.srcDir), baselinesDir, dirs[0]))
	if !ok || len(res.Exits) != 2 || res.Exits[1] != 3 || res.NotRun != 1 {
		t.Errorf("result = %+v, %t", res, ok)
	}
}

func TestABaselineOfASourceResumedFromABranchIsRefused(t *testing.T) {
	f := newBaselineFixture(t, nil)
	mustUpdate(t, f.srcDir, func(m *Manifest) { m.Repos[0].PinFrom = true })
	_, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	if !errors.Is(err, agentworkspace.ErrNoPin) {
		t.Fatalf("err = %v, want ErrNoPin", err)
	}
	if f.ld.builds != 0 {
		t.Error("a build ran")
	}
}

func TestTheBaselineChecksOutThePinWithNoFilterDriverAndTheStartContent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	f := newBaselineFixture(t, func(ws string) {
		a := filepath.Join(ws, "a")
		g := testGit(t)
		filterFiles(t, g, a)
		writeFile(t, filepath.Join(a, "README"), "uncommitted at the start\n")
		writeFile(t, filepath.Join(a, "new.txt"), "untracked at the start\n")
	})
	m := [3]string{}
	m[0], m[1], m[2] = filterDrivers(t)
	var readme, untracked string
	prev := f.ld.build
	f.ld.build = func(ctx context.Context, mounts map[string]buildMount) ([]int, string, error) {
		repo := f.repo(t, "a").Path
		src := mounts[repo].src
		r, _ := os.ReadFile(filepath.Join(src, "README"))
		u, _ := os.ReadFile(filepath.Join(src, "new.txt"))
		readme, untracked = string(r), string(u)
		return prev(ctx, mounts)
	}
	for _, p := range m {
		os.Remove(p) // what Make ran over the person's own tree does not count
	}
	if _, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
	if readme != "uncommitted at the start\n" || untracked != "untracked at the start\n" {
		t.Errorf("the build's tree: README %q, new.txt %q", readme, untracked)
	}
	if ran := markers(t, m[:]...); len(ran) > 0 {
		t.Errorf("the person's filter drivers ran over the pin: %v", ran)
	}
}

func TestAnInterruptedBaselineIsRebuiltFromNothing(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	good := f.ld.build
	f.ld.build = func(_ context.Context, mounts map[string]buildMount) ([]int, string, error) {
		for _, m := range mounts {
			if strings.Contains(m.src, string(filepath.Separator)+cachesDir+string(filepath.Separator)) && !m.volume {
				os.WriteFile(filepath.Join(m.src, "stale.txt"), []byte("half"), 0o600)
			}
		}
		return nil, "", errors.New("the build was cut off")
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err == nil {
		t.Fatal("a failed build gave a place")
	}
	if entries, _ := stateEntries(f.state); len(entries) != 2 { // the source and baselines/
		t.Errorf("the state directory holds %d entries after the failed derive", len(entries))
	}
	dirs := baselineDirs(t, f)
	if len(dirs) != 1 {
		t.Fatalf("baseline directories = %v", dirs)
	}
	bdir := filepath.Join(filepath.Dir(f.srcDir), baselinesDir, dirs[0])
	if _, err := os.Stat(filepath.Join(bdir, "done")); err == nil {
		t.Fatal("an interrupted build is done")
	}
	f.ld.build = good
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bdir, "done")); err != nil {
		t.Errorf("the rebuilt baseline is not done: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bdir, cachesDir, "go-build", "stale.txt")); err == nil {
		t.Error("the rebuilt baseline kept what the interrupted build wrote")
	}
}

func TestSweepRemovesBaselinesNothingNeeds(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(filepath.Dir(f.srcDir), baselinesDir)
	named := baselineDirs(t, f)[0]
	unfinished := filepath.Join(root, strings.Repeat("0", 64))
	mkdir(t, filepath.Join(unfinished, cachesDir))
	held := filepath.Join(root, strings.Repeat("1", 64))
	mkdir(t, held)
	lock, err := LockDir(held)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	f.m.o.BaselineMaxAge = -1 // no wait: only what a place names stays

	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unfinished); err == nil {
		t.Error("a baseline with no done file and no holder survived")
	}
	if _, err := os.Stat(held); err != nil {
		t.Errorf("a baseline whose build is running was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, named)); err != nil {
		t.Errorf("a baseline a live place names was removed: %v", err)
	}
	// Once the place is gone, the baseline is not needed, once it has not been taken
	// for longer than the grace a baseline always has.
	if _, err := f.m.Abandon(ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-time.Hour)
	for _, p := range []string{"done", "used"} {
		os.Chtimes(filepath.Join(root, named, p), longAgo, longAgo)
	}
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, named)); err == nil {
		t.Error("a finished baseline no place names survived the sweep")
	}
}

func TestABaselineDoesNotCountAgainstTheCap(t *testing.T) {
	f := newBaselineFixture(t, nil)
	f.m.o.MaxPlaces = 2 // the source and one derived place
	if _, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands}); err != nil {
		t.Fatal(err)
	}
}

func TestABaselineWhoseOutputPassesTheBoundIsEndedAndRecorded(t *testing.T) {
	f := newBaselineFixture(t, nil)
	f.m.o.MaxPlanOutput = 64
	prev := f.ld.build
	f.ld.build = func(ctx context.Context, m map[string]buildMount) ([]int, string, error) {
		exits, _, err := prev(ctx, m)
		return exits[:1], strings.Repeat("z", 1000), err
	}
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	if err != nil {
		t.Fatal(err)
	}
	dirs := baselineDirs(t, f)
	bdir := filepath.Join(filepath.Dir(f.srcDir), baselinesDir, dirs[0])
	res, ok := readBaseline(bdir)
	if !ok || !res.Overflow {
		t.Fatalf("result = %+v, %t, want an overflow recorded", res, ok)
	}
	if fi, err := os.Stat(filepath.Join(bdir, "build.out")); err != nil || fi.Size() > 64 {
		t.Errorf("build.out = %v, %v; want it cut at the bound", fi, err)
	}
	if notes := strings.Join(made.Notes, "\n"); !strings.Contains(notes, "output passed the bound") {
		t.Errorf("notes = %q", made.Notes)
	}
}

func TestABaselineThatPassesItsTimeoutIsEndedAndRecorded(t *testing.T) {
	old := baselineTimeout
	baselineTimeout = 200 * time.Millisecond
	defer func() { baselineTimeout = old }()
	f := newBaselineFixture(t, nil)
	f.ld.build = func(ctx context.Context, _ map[string]buildMount) ([]int, string, error) {
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	made, err := f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	if err != nil {
		t.Fatal(err)
	}
	dirs := baselineDirs(t, f)
	res, ok := readBaseline(filepath.Join(filepath.Dir(f.srcDir), baselinesDir, dirs[0]))
	if !ok || !res.TimedOut {
		t.Fatalf("result = %+v, %t, want a timeout recorded", res, ok)
	}
	if notes := strings.Join(made.Notes, "\n"); !strings.Contains(notes, "timed out") {
		t.Errorf("notes = %q", made.Notes)
	}
}

func TestABaselineWhoseStatusFileIsAFIFOHasUnknownStatusesAndDoesNotHang(t *testing.T) {
	f := newBaselineFixture(t, nil)
	f.ld.build = func(_ context.Context, mounts map[string]buildMount) ([]int, string, error) {
		if err := syscall.Mkfifo(filepath.Join(mounts[baselineStatusTarget].src, "exit"), 0o600); err != nil {
			t.Skipf("no FIFOs: %v", err)
		}
		return nil, "", nil
	}
	var made agentworkspace.Made
	var err error
	within(t, 30*time.Second, func() {
		made, err = f.m.Derive(context.Background(), f.srcID, agentworkspace.DeriveRequest{Baseline: twoCommands})
	})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := readBaseline(filepath.Join(filepath.Dir(f.srcDir), baselinesDir, baselineDirs(t, f)[0]))
	if !ok || !res.ExitsUnknown || len(res.Exits) != 0 || res.NotRun != 0 {
		t.Errorf("result = %+v, %t, want unknown statuses", res, ok)
	}
	if notes := strings.Join(made.Notes, "\n"); !strings.Contains(notes, "not known") {
		t.Errorf("notes = %q", made.Notes)
	}
}

func TestABaselineANamedRunOrUsedRecentlyIsKept(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	root := filepath.Join(filepath.Dir(f.srcDir), baselinesDir)
	old := time.Now().Add(-48 * time.Hour)
	// A finished baseline built two days ago, with nothing naming it, but taken an hour ago.
	recent := filepath.Join(root, strings.Repeat("2", 64))
	mkdir(t, recent)
	writeFile(t, filepath.Join(recent, "done"), "done\n")
	writeFile(t, filepath.Join(recent, "result.json"), "{}")
	writeFile(t, filepath.Join(recent, "used"), "an hour ago\n")
	os.Chtimes(filepath.Join(recent, "done"), old, old)
	hourAgo := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(recent, "used"), hourAgo, hourAgo)
	// Another that was last taken two days ago.
	stale := filepath.Join(root, strings.Repeat("3", 64))
	mkdir(t, stale)
	writeFile(t, filepath.Join(stale, "done"), "done\n")
	writeFile(t, filepath.Join(stale, "used"), "two days ago\n")
	for _, p := range []string{"done", "used"} {
		os.Chtimes(filepath.Join(stale, p), old, old)
	}
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("a baseline taken an hour ago was removed: %v", err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("a baseline last taken two days ago was kept")
	}

	// A baseline a run names stays, however old.
	plan := agentworkspace.Plan{Baseline: twoCommands, Run: []agentworkspace.PlanCommand{cmd("true")}}
	rp, err := f.m.prepareRun(ctx, f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.discard(ctx, f.m)
	if got := mustManifest(t, rp.dir).BaselineKey; got == "" || got != rp.baselineKey {
		t.Fatalf("the run's manifest names baseline %q, want %q", got, rp.baselineKey)
	}
	for _, p := range []string{"done", "used"} {
		os.Chtimes(filepath.Join(rp.baselineDir, p), old, old)
	}
	f.m.o.BaselineMaxAge = -1
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rp.baselineDir); err != nil {
		t.Errorf("a baseline a run names was removed: %v", err)
	}
}

func TestSweepNeverRemovesABaselineTakenInTheLastMinute(t *testing.T) {
	f := newBaselineFixture(t, nil)
	root := filepath.Join(filepath.Dir(f.srcDir), baselinesDir)
	fresh := filepath.Join(root, strings.Repeat("4", 64))
	mkdir(t, fresh)
	writeFile(t, filepath.Join(fresh, "done"), "done\n")
	writeFile(t, filepath.Join(fresh, "used"), "now\n")
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(filepath.Join(fresh, "done"), old, old)
	stale := filepath.Join(root, strings.Repeat("5", 64))
	mkdir(t, stale)
	writeFile(t, filepath.Join(stale, "done"), "done\n")
	writeFile(t, filepath.Join(stale, "used"), "two minutes ago\n")
	twoMin := time.Now().Add(-2 * time.Minute)
	for _, p := range []string{"done", "used"} {
		os.Chtimes(filepath.Join(stale, p), twoMin, twoMin)
	}
	f.m.o.BaselineMaxAge = -1 // no wait at all
	if _, err := f.m.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a baseline taken just now was swept: %v", err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("a baseline last taken two minutes ago, with no wait, was kept")
	}
}

// A build whose maker was killed left its container running, its volume and overlay
// directories that are root's. The sweep removes the container before the volume it
// uses, and empties the directories through a container; what docker does not remove
// keeps the directory, which names it, for the next sweep.
func TestSweepLeavesWhatABaselinesRecordDoesNotOwn(t *testing.T) {
	f := newBaselineFixture(t, nil)
	dir := filepath.Join(filepath.Dir(f.srcDir), baselinesDir, strings.Repeat("6", 64))
	mkdir(t, dir)
	if err := writeBuilding(dir, baselineBuild{ID: f.srcID, Image: "img"}); err != nil {
		t.Fatal(err)
	}
	f.docker.mu.Lock()
	f.docker.calls = nil
	f.docker.mu.Unlock()
	if _, err := f.m.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory is still there: %v", err)
	}
	for _, c := range f.docker.calls {
		if strings.Contains(c, "label="+checkoutLabel+"="+f.srcID) {
			t.Errorf("the sweep went for the containers of a place: %s", c)
		}
	}
}

func TestSweepRemovesWhatAKilledBaselineBuildLeft(t *testing.T) {
	ctx := context.Background()
	f := newBaselineFixture(t, nil)
	dir := filepath.Join(filepath.Dir(f.srcDir), baselinesDir, strings.Repeat("6", 64))
	overlays := filepath.Join(dir, "overlays")
	mkdir(t, filepath.Join(overlays, "0", "work", "work"))
	const id = "baseline-666666666666-x"
	if err := writeBuilding(dir, baselineBuild{ID: id, Image: "img"}); err != nil {
		t.Fatal(err)
	}
	label := "--filter label=" + checkoutLabel + "=" + id
	f.docker.mu.Lock()
	f.docker.calls = nil
	f.docker.rules = append([]fakeRule{
		{has: "ps -aq --no-trunc " + label, out: "leftbox\n"},
		{has: "volume rm -f " + id, exit: 1},
		{has: "volume ls -q " + label, out: id + "-ov-0\n"},
	}, f.docker.rules...)
	f.docker.mu.Unlock()
	box := func() {
		f.ld.mu.Lock()
		defer f.ld.mu.Unlock()
		f.ld.boxes["leftbox"] = &sweepBox{name: "leftbox", id: "leftbox", running: true}
	}
	box()

	if _, err := f.m.Sweep(ctx); err == nil {
		t.Error("a sweep that could not remove the build's volume gave no error")
	}
	if _, err := os.Stat(filepath.Join(dir, buildingFile)); err != nil {
		t.Fatalf("what names the build went before its volume did: %v", err)
	}

	f.docker.mu.Lock()
	f.docker.calls = nil
	f.docker.rules = slices.Delete(f.docker.rules, 1, 2)
	f.docker.mu.Unlock()
	box()
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	at := -1
	for _, want := range []string{"rm -f -v leftbox", "volume rm -f " + id + "-ov-0", "-v " + overlays + ":/s img"} {
		i := slices.IndexFunc(f.docker.calls, func(c string) bool { return strings.Contains(c, want) })
		if i <= at {
			t.Errorf("docker command %q is number %d, after number %d is wanted; calls:\n%s", want, i, at, strings.Join(f.docker.calls, "\n"))
		}
		at = i
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the killed build's directory is still there: %v", err)
	}
}
