package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// noFetch is a runner that writes nothing and reports that its commands ran.
// Its calls are counted in *calls.
func noFetch(calls *int) fetch.Runner {
	return fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		*calls++
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
}

// makeWithEcosystem makes a place over the fixture's folder that names eco, and
// returns its id.
func makeWithEcosystem(t *testing.T, f *dockerFixture, eco string) string {
	t.Helper()
	req := makeRequest(f.ws)
	req.Ecosystems = []string{eco}
	made, err := f.m.Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return made.ID
}

// TestDockerFetchBringsAGoSumChange has the go fetch change go.sum in the place's
// copy: the change comes back into the clone, and Files names it relative to the
// location, as the repository's path joined with the file's.
func TestDockerFetchBringsAGoSumChange(t *testing.T) {
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Input, "go.sum"), "fetched\n")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "go")
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" || !slices.Equal(res.Files, []string{"a/go.sum"}) {
		t.Fatalf("Fetch = %+v, want ran, nothing failed, and a/go.sum brought", res)
	}
	got, err := os.ReadFile(filepath.Join(cloneOf(t, f.state, "a"), "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "fetched\n" {
		t.Errorf("the clone's go.sum = %q, want the fetched content", got)
	}
}

// TestDockerFetchReadsTheStartHead changes the clone's go.sum after the place
// started. The fetch's preparation compares the place's copy with the file at the
// repository's start head, read from the person's repository, so the difference
// is the start's content against the clone's, not the clone against itself.
func TestDockerFetchReadsTheStartHead(t *testing.T) {
	var prepared *fetch.Prepared
	old := fetchPrepared
	fetchPrepared = func(p *fetch.Prepared) { prepared = p }
	t.Cleanup(func() { fetchPrepared = old })

	var calls int
	f := fetchFixture(t, noFetch(&calls), "go")
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")
	writeFile(t, filepath.Join(cloneOf(t, f.state, "a"), "go.sum"), "agent edit\n")

	if _, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"}); err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("the fetch was not prepared")
	}
	var found bool
	for _, d := range prepared.Diffs {
		if d.Path == "go.sum" {
			found = true
			if d.Changed == 0 {
				t.Errorf("go.sum differs from its start content by %d lines, want a change", d.Changed)
			}
		}
	}
	if !found {
		t.Fatal("the preparation has no diff for go.sum")
	}
}

// TestDockerFetchInsideAVendorDirThatHeadTracks has the go fetch in a/vendor/mod,
// a directory under a name the walk enters only when HEAD tracks something under
// it. HEAD tracks vendor/mod/go.sum, so the fetch runs and brings the change back.
func TestDockerFetchInsideAVendorDirThatHeadTracks(t *testing.T) {
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		// The request's directory is vendor/mod, so its files are in the input there.
		writeFile(t, filepath.Join(job.Input, "vendor", "mod", "go.sum"), "fetched\n")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "go")
	a := filepath.Join(f.ws, "a")
	mkdir(t, filepath.Join(a, "vendor", "mod"))
	commit(t, f.g, a, "vendor/mod/go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a/vendor/mod"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" || !slices.Equal(res.Files, []string{"a/vendor/mod/go.sum"}) {
		t.Fatalf("Fetch = %+v, want ran, nothing failed, and a/vendor/mod/go.sum brought", res)
	}
}

// TestDockerFetchSkipsWhatEveryEcosystemFills has a go fetch in a project that
// also holds what npm filled: the walk skips npm's node_modules, which go does
// not name, and go's vendor, which HEAD tracks nothing under.
func TestDockerFetchSkipsWhatEveryEcosystemFills(t *testing.T) {
	var prepared *fetch.Prepared
	old := fetchPrepared
	fetchPrepared = func(p *fetch.Prepared) { prepared = p }
	t.Cleanup(func() { fetchPrepared = old })

	var calls int
	f := fetchFixture(t, noFetch(&calls), "go", "npm")
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")
	clone := cloneOf(t, f.state, "a")
	for _, dir := range []string{"node_modules/x", "vendor/y"} {
		mkdir(t, filepath.Join(clone, filepath.FromSlash(dir)))
		writeFile(t, filepath.Join(clone, filepath.FromSlash(dir), "go.mod"), "module other\n")
	}

	if _, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"}); err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("the fetch was not prepared")
	}
	for dir, why := range map[string]string{"node_modules": "never entered", "vendor": "tracks no file"} {
		if !slices.ContainsFunc(prepared.Skipped, func(s fetch.Skip) bool { return s.Path == dir && strings.Contains(s.Why, why) }) {
			t.Errorf("Skipped = %+v, want %s with a reason holding %q", prepared.Skipped, dir, why)
		}
	}
	for path := range prepared.Files {
		if strings.HasPrefix(path, "node_modules/") || strings.HasPrefix(path, "vendor/") {
			t.Errorf("the fetch copied %s", path)
		}
	}
}

// TestNewDockerRefusesADirNameThatIsNotOne: each name an ecosystem gives for a
// fetch's walk is one path element.
func TestNewDockerRefusesADirNameThatIsNotOne(t *testing.T) {
	g := newDockerFixture(t).g
	for _, bad := range []string{"", ".", "..", "a/b", "/a", "a/", "a\x00"} {
		for _, dirs := range []ecosystem.Dirs{{Never: []string{"ok", bad}}, {OnlyTracked: []string{"ok", bad}}} {
			eco := goEcosystem(func(e *testEcosystem) { e.dirs = dirs })
			_, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), User: currentUser(), Docker: newFakeDocker(), Git: g, Ecosystems: []ecosystem.Ecosystem{eco}, FetchRunner: noFetch(new(int))})
			if err == nil || !strings.Contains(err.Error(), "is not the name of one directory") {
				t.Errorf("NewDocker with %+v = %v, want it refused", dirs, err)
			}
		}
	}
}

// TestDockerFetchRefusesADirOutsideAClone asks for directories no clone holds: the
// location itself, a directory of a repository that the repository ignores (an
// overlay), and one under it. Each is a result that did not land, with no error,
// and the fetch's commands never run.
func TestDockerFetchRefusesADirOutsideAClone(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "go")
	id := makeWithEcosystem(t, f, "go")
	if err := UpdateManifest(onlyPlace(t, f.state), func(mf *Manifest) { mf.Ignored = []string{"a/build"} }); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "a/build", "a/build/x", "nowhere"} {
		res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: dir})
		if err != nil {
			t.Errorf("Fetch of %q = error %v, want a result", dir, err)
			continue
		}
		shown := dir
		if shown == "" {
			shown = "."
		}
		if res.Ran || res.Failed != shown+" is not in a cloned repository" {
			t.Errorf("Fetch of %q = %+v, want it refused as not in a cloned repository", dir, res)
		}
	}
	if calls != 0 {
		t.Errorf("the fetch ran %d times, want none", calls)
	}
}

// TestDockerFetchRunsAfterFetchInThePlace has the npm ecosystem's after-fetch
// step fail in the place: the fetch ran and brought nothing wrong, so Ran is set,
// and Failed names the step and carries its output.
func TestDockerFetchRunsAfterFetchInThePlace(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "npm")
	f.docker.rules = append([]fakeRule{{has: "npm install --offline", exit: 1, out: "ERR boom\n"}}, f.docker.rules...)
	id := makeWithEcosystem(t, f, "npm")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "npm", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || !strings.Contains(res.Failed, "after-fetch npm install --offline") || !strings.Contains(res.Failed, "exited 1") {
		t.Errorf("Fetch = %+v, want ran, and the after-fetch step named as failed", res)
	}
	if !strings.Contains(res.Output, "ERR boom") {
		t.Errorf("Output = %q, want the step's output", res.Output)
	}
	steps := requireCalls(t, f.docker, "npm install --offline", true)
	if argvAt(steps[0], "-e", "npm_config_offline=true") < 0 {
		t.Errorf("the after-fetch step lacks the npm offline variable: %s", steps[0])
	}
	if calls != 1 {
		t.Errorf("the fetch's commands ran %d times, want once", calls)
	}
}

// TestDockerFetchRunsAfterFetchWithTheImagesPATH: an after-fetch step runs with the
// PATH the image sets, as Make recorded it (a rust image keeps cargo in
// /usr/local/cargo/bin, off the fixed PATH), and not the place's fixed PATH.
func TestDockerFetchRunsAfterFetchWithTheImagesPATH(t *testing.T) {
	const imagePath = "/usr/local/cargo/bin:/usr/local/bin:/usr/bin:/bin"
	var calls int
	f := fetchFixture(t, noFetch(&calls), "npm")
	f.docker.rules = append([]fakeRule{
		{has: "npm install --offline", exit: 1, out: "ERR boom\n"},
		{has: "{{json .Config.Env}}", out: `["PATH=` + imagePath + `","RUSTUP_HOME=/usr/local/rustup"]` + "\n"},
	}, f.docker.rules...)
	id := makeWithEcosystem(t, f, "npm")
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if mf.ImagePath != imagePath {
		t.Fatalf("manifest ImagePath = %q, want the image's %q", mf.ImagePath, imagePath)
	}

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "npm", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Failed, "after-fetch npm install --offline") {
		t.Fatalf("Fetch = %+v, want the after-fetch step to have run", res)
	}
	step := requireCalls(t, f.docker, "npm install --offline", true)
	if !strings.Contains(step[0], "PATH="+imagePath) {
		t.Errorf("the step ran without the image's PATH: %s", step[0])
	}
	if strings.Contains(step[0], "PATH="+fixedPATH) {
		t.Errorf("the step ran with the fixed PATH: %s", step[0])
	}
}

// fetchFixture is a dockerFixture over the repositories a and b, whose maker
// holds the stand-in ecosystems named, and whose fetch runs through runner (nil
// takes one that must never run). The fake docker answers the place's commands.
func fetchFixture(t *testing.T, runner fetch.Runner, names ...string) *dockerFixture {
	t.Helper()
	f := newDockerFixture(t)
	var ecos []ecosystem.Ecosystem
	for _, n := range names {
		ecos = append(ecos, standIn(t, n))
	}
	if runner == nil {
		runner = fetch.RunnerFunc(func(context.Context, fetch.Job) (fetch.Result, error) {
			t.Error("the fixture's fetch ran")
			return fetch.Result{}, errors.New("the fixture's fetch must not run")
		})
	}
	f.m = makerOver(t, f, ecos, runner, f.docker)
	f.m.o.ResolveCache = keptCaches(t)
	return f
}

// answeredDocker makes the fixture's maker answer the inspect, ps and rm commands
// a place's container needs, as sweepDocker does, so that a fetch can attach to a
// place the test made. It returns the docker the maker now uses.
func answeredDocker(f *dockerFixture) *sweepDocker {
	sd := newSweepDocker(&packDocker{fakeDocker: f.docker})
	f.m.o.Docker = sd
	return sd
}

// makerOver is a DockerMaker over the fixture's state and lock directories, with
// the ecosystems, the docker seam and the fetch runner given. A test makes one,
// then makes another over the same state with a changed config, as a later run
// of the program would.
func makerOver(t *testing.T, f *dockerFixture, ecos []ecosystem.Ecosystem, runner fetch.Runner, d container.Docker) *DockerMaker {
	t.Helper()
	m, err := NewDocker(DockerOptions{
		StateDir:     f.state,
		LockDir:      filepath.Join(filepath.Dir(f.state), "lock"),
		User:         currentUser(),
		Docker:       d,
		Git:          f.g,
		Ecosystems:   ecos,
		FetchRunner:  runner,
		ResolveCache: resolveTo(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestFetchReachesOnlyTheHostsRecordedAtMake widens the go ecosystem's hosts in
// the config after Make, with a new maker over the same state. The request built
// from the wider config names the new host, but the fetch's job reaches only the
// hosts Make recorded.
func TestFetchReachesOnlyTheHostsRecordedAtMake(t *testing.T) {
	var jobs []fetch.Job
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		jobs = append(jobs, job)
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "go")
	sd := answeredDocker(f)
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	id := makeWithEcosystem(t, f, "go")
	crashed(t, f, id) // the process that made the place has exited: its locks are free

	wider := goEcosystem(func(e *testEcosystem) { e.fetch.Hosts = append(e.fetch.Hosts, "evil.example.com") })
	req, err := wider.Dependencies(".", nil)
	if err != nil || !slices.Contains(req.Hosts, "evil.example.com") {
		t.Fatalf("the wider config's request = %+v, %v; want evil.example.com named", req.Hosts, err)
	}
	f.m = makerOver(t, f, []ecosystem.Ecosystem{wider}, runner, sd)

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("Fetch = %+v, want the fetch to run", res)
	}
	want := []string{"proxy.golang.org", "sum.golang.org"}
	if len(jobs) != 1 || !slices.Equal(jobs[0].Hosts, want) {
		t.Fatalf("the fetch job reached %v, want only the recorded hosts %v", jobs, want)
	}
}

// TestFetchRefusesAnEcosystemWithNoHostsRecorded: a place whose manifest records
// no fetch hosts for an ecosystem it names runs no fetch, since nothing says
// what the fetch may reach.
func TestFetchRefusesAnEcosystemWithNoHostsRecorded(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "go")
	answeredDocker(f)
	id := makeWithEcosystem(t, f, "go")
	crashed(t, f, id)
	if err := UpdateManifest(onlyPlace(t, f.state), func(mf *Manifest) { mf.FetchHosts = nil }); err != nil {
		t.Fatal(err)
	}

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ran || !strings.Contains(res.Failed, "no fetch hosts recorded") {
		t.Errorf("Fetch = %+v, want it refused for no recorded hosts", res)
	}
	if calls != 0 {
		t.Errorf("the fetch ran %d times, want none", calls)
	}
}

// TestMakeRecordsTheEcosystemsAndTheirHosts makes a place that names the go
// ecosystem: the place's manifest records the name, and Made gives the hosts
// the go fetch may reach, from the config. A name the config does not hold is
// refused before anything is made.
func TestMakeRecordsTheEcosystemsAndTheirHosts(t *testing.T) {
	f := fetchFixture(t, nil, "go")
	ctx := context.Background()
	req := makeRequest(f.ws)
	req.Ecosystems = []string{"go"}
	made, err := f.m.Make(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := made.FetchHosts["go"], []string{"proxy.golang.org", "sum.golang.org"}; !slices.Equal(got, want) || len(made.FetchHosts) != 1 {
		t.Errorf("FetchHosts = %v, want go: %v", made.FetchHosts, want)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mf.Ecosystems, []string{"go"}) {
		t.Errorf("manifest Ecosystems = %v, want [go]", mf.Ecosystems)
	}
}

// TestMakeRefusesAnEcosystemTheConfigLacks checks that Make refuses a name the
// maker's config does not hold, making nothing, and that NewDocker refuses a
// config that lists one ecosystem twice.
func TestMakeRefusesAnEcosystemTheConfigLacks(t *testing.T) {
	f := fetchFixture(t, nil, "go")
	req := makeRequest(f.ws)
	req.Ecosystems = []string{"npm"}
	if _, err := f.m.Make(context.Background(), req); err == nil {
		t.Fatal("Make of an ecosystem the config lacks did not fail")
	}
	requireCalls(t, f.docker, "run", false)

	goEco := goEcosystem(nil)
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), Docker: newFakeDocker(), Git: f.g, Ecosystems: []ecosystem.Ecosystem{goEco, goEco}, FetchRunner: noFetch(new(int))}); err == nil {
		t.Error("NewDocker with one ecosystem listed twice did not fail")
	}
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), Docker: newFakeDocker(), Git: f.g, Ecosystems: []ecosystem.Ecosystem{goEco}}); err == nil || !strings.Contains(err.Error(), "FetchRunner or a FetchProxy") {
		t.Errorf("NewDocker with ecosystems but no runner or proxy = %v, want it refused", err)
	}
}
