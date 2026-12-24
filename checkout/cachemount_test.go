package checkout

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// argvAt is the index of the docker argument flag followed by value in the command
// line run, or -1 when the pair is not there.
func argvAt(run, flag, value string) int {
	f := strings.Fields(run)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == flag && f[i+1] == value {
			return i
		}
	}
	return -1
}

// shippedEcosystem is the shipped ecosystem name, with its config changed by change.
// change must copy any slice it alters: the shipped config is not to be changed.
func shippedEcosystem(t *testing.T, name string, change func(*ecosystem.Config)) ecosystem.Ecosystem {
	t.Helper()
	shipped, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	cfg := shipped[name]
	if change != nil {
		change(&cfg)
	}
	e, err := ecosystem.FromConfig(name, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// cacheMakerWith is cacheMakerIn over the ecosystems ecos, with env as the maker's
// environment.
func cacheMakerWith(t *testing.T, g *Git, state, lock string, d container.Docker, resolve cacheResolver, ecos []ecosystem.Ecosystem, env []string) *DockerMaker {
	t.Helper()
	m, err := NewDocker(DockerOptions{
		StateDir: state, LockDir: lock, User: currentUser(), Docker: d, Git: g,
		Ecosystems: ecos, FetchRunner: noFetch(new(int)), ResolveCache: resolve, Env: env,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestMakeMountsEachKindOfGoCache makes a clone-mode place with the go caches. The
// module cache is present, so it is an overlay volume at its place, read-write and
// made without metacopy. The build cache is per-place: a directory under the place's
// caches, bound read-write. Both caches' variables are set, with go's offline ones.
func TestMakeMountsEachKindOfGoCache(t *testing.T) {
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": build}))
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	pdir := onlyPlace(t, f.state)
	mf, err := ReadManifest(pdir)
	if err != nil {
		t.Fatal(err)
	}
	gomod, gobuild := cacheNamed(t, mf.Caches, "mod"), cacheNamed(t, mf.Caches, "build")
	if gomod.Volume == "" || gomod.Dir != "" || gomod.Fallback != "" {
		t.Errorf("mod cache = %+v, want an overlay volume and no directory of the place's", gomod)
	}
	if want := filepath.Join(pdir, cachesDir, "go-build"); gobuild.Dir != want || gobuild.Volume != "" {
		t.Errorf("build cache = %+v, want the directory %s and no volume", gobuild, want)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	if argvAt(run, "--mount", "type=volume,src="+gomod.Volume+",dst="+mod+",volume-nocopy") < 0 {
		t.Errorf("the container lacks the module cache's overlay volume %s at %s: %s", gomod.Volume, mod, run)
	}
	if argvAt(run, "--mount", "type=bind,src="+gobuild.Dir+",dst="+build) < 0 {
		t.Errorf("the container lacks the build cache's directory at %s: %s", build, run)
	}
	for _, v := range []string{"GOMODCACHE=" + mod, "GOCACHE=" + build, "GOPROXY=off", "GONOSUMDB=*", "GOTOOLCHAIN=auto", "GOPATH=" + placeHome + "/go"} {
		if argvAt(run, "-e", v) < 0 {
			t.Errorf("the container lacks -e %s: %s", v, run)
		}
	}
	for _, c := range requireCalls(t, f.docker, "lowerdir="+mod, true) {
		if strings.Contains(c, "metacopy") {
			t.Errorf("the cache's overlay has metacopy: %s", c)
		}
	}
}

// TestMakeMakesAnEmptyLowerForAMissingSharedCache: a shared overlay cache whose host
// directory does not exist is overlaid on an empty directory under the place's caches,
// which Make creates and the record names.
func TestMakeMakesAnEmptyLowerForAMissingSharedCache(t *testing.T) {
	mod := filepath.Join(keptDir(t), "mod")
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")}))
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	pdir := onlyPlace(t, f.state)
	mf, err := ReadManifest(pdir)
	if err != nil {
		t.Fatal(err)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")
	want := filepath.Join(pdir, cachesDir, "go-mod-lower")
	if gomod.Dir != want || gomod.Volume == "" {
		t.Fatalf("mod cache = %+v, want the lower %s under an overlay volume", gomod, want)
	}
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() {
		t.Errorf("the empty lower %s was not made: %v", want, err)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	if argvAt(run, "--mount", "type=volume,src="+gomod.Volume+",dst="+mod+",volume-nocopy") < 0 {
		t.Errorf("the container lacks the overlay of the missing cache: %s", run)
	}
	requireCalls(t, f.docker, "lowerdir="+want+",", true)
}

// TestMakeMountsASharedCacheWithoutOverlayReadOnly: a shared cache with no overlay
// is a read-only bind of its host directory when that exists, and skipped when it
// does not.
func TestMakeMountsASharedCacheWithoutOverlayReadOnly(t *testing.T) {
	noOverlay := func(c *ecosystem.Config) {
		c.Caches = slices.Clone(c.Caches)
		for i := range c.Caches {
			if c.Caches[i].Name == "mod" {
				c.Caches[i].Overlay = false
			}
		}
	}
	for _, tc := range []struct {
		name    string
		present bool
	}{{"present", true}, {"missing", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mod := filepath.Join(keptDir(t), "mod")
			if tc.present {
				if err := os.Mkdir(mod, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f := newDockerFixture(t)
			eco := shippedEcosystem(t, "go", noOverlay)
			f.m = cacheMakerWith(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker,
				resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")}),
				[]ecosystem.Ecosystem{eco}, nil)
			if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
				t.Fatal(err)
			}
			mf, err := ReadManifest(onlyPlace(t, f.state))
			if err != nil {
				t.Fatal(err)
			}
			gomod := cacheNamed(t, mf.Caches, "mod")
			run := requireCalls(t, f.docker, "run -d --init", true)[0]
			if !tc.present {
				if !strings.Contains(gomod.Skipped, "the host cache does not exist") {
					t.Errorf("mod cache = %+v, want it skipped for the missing host directory", gomod)
				}
				if argvAt(run, "--mount", "type=bind,src="+mod+",dst="+mod+",readonly") >= 0 {
					t.Errorf("a skipped cache is mounted: %s", run)
				}
				return
			}
			if gomod.Skipped != "" || gomod.Volume != "" {
				t.Errorf("mod cache = %+v, want it mounted read-only with no volume", gomod)
			}
			if argvAt(run, "--mount", "type=bind,src="+mod+",dst="+mod+",readonly") < 0 {
				t.Errorf("the container lacks the read-only bind of %s: %s", mod, run)
			}
		})
	}
}

// TestMakeInRWModeMountsTheCachesAndSetsTheirVariables makes an rw place over the
// go caches while overlays are available: the module cache is the overlay volume,
// and the variables are set as in clone mode.
func TestMakeInRWModeMountsTheCachesAndSetsTheirVariables(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	d := newFakeDocker()
	m := cacheMakerIn(t, g, filepath.Join(root, "state"), filepath.Join(root, "lock"), d,
		resolveTo(map[string]string{"mod": mod, "build": build}))
	req := goRequest(app)
	req.Mode = agentworkspace.ModeRW
	if _, err := m.Make(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, filepath.Join(root, "state")))
	if err != nil {
		t.Fatal(err)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")
	run := requireCalls(t, d, "run -d --init", true)[0]
	if gomod.Volume == "" || argvAt(run, "--mount", "type=volume,src="+gomod.Volume+",dst="+mod+",volume-nocopy") < 0 {
		t.Errorf("the rw container lacks the module cache's overlay: mod %+v, run %s", gomod, run)
	}
	if argvAt(run, "-e", "GOMODCACHE="+mod) < 0 || argvAt(run, "-e", "GOPROXY=off") < 0 {
		t.Errorf("the rw container lacks the cache or offline variables: %s", run)
	}
}

// TestMakeInRWModeFallsBackToAReadOnlyBindWithoutOverlays: the docker is rootless,
// so an overlay cache is a read-only bind of its host directory, the record gives
// the reason, and Make says so in its notes.
func TestMakeInRWModeFallsBackToAReadOnlyBindWithoutOverlays(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	mod := keptDir(t)
	d := newFakeDocker()
	for i := range d.rules {
		if d.rules[i].has == "info --format" {
			d.rules[i].out = `{"SecurityOptions":["name=rootless"],"OperatingSystem":"Ubuntu"}`
		}
	}
	m := cacheMakerIn(t, g, filepath.Join(root, "state"), filepath.Join(root, "lock"), d,
		resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")}))
	req := goRequest(app)
	req.Mode = agentworkspace.ModeRW
	made, err := m.Make(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, filepath.Join(root, "state")))
	if err != nil {
		t.Fatal(err)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")
	if gomod.Fallback == "" || gomod.Volume != "" || gomod.Skipped != "" {
		t.Errorf("mod cache = %+v, want a fallback with no volume", gomod)
	}
	run := requireCalls(t, d, "run -d --init", true)[0]
	if argvAt(run, "--mount", "type=bind,src="+mod+",dst="+mod+",readonly") < 0 {
		t.Errorf("the container lacks the read-only fallback of %s: %s", mod, run)
	}
	requireCalls(t, d, "lowerdir=", false)
	if !slices.ContainsFunc(made.Notes, func(n string) bool { return strings.Contains(n, "is read-only in the place") }) {
		t.Errorf("notes = %q, want the fallback said", made.Notes)
	}
}

// TestMakeNotesASkippedCacheInBothModes: a cache that is not mounted is noted in the
// place's notes, in clone mode and in rw mode, with the reason it was skipped. The
// module cache is not an overlay and its host directory is missing, so it is skipped;
// the build cache is mounted and is not noted.
func TestMakeNotesASkippedCacheInBothModes(t *testing.T) {
	noOverlay := func(c *ecosystem.Config) {
		c.Caches = slices.Clone(c.Caches)
		for i := range c.Caches {
			if c.Caches[i].Name == "mod" {
				c.Caches[i].Overlay = false
			}
		}
	}
	const want = "cache go/mod is not mounted: the host cache does not exist"
	resolve := func() cacheResolver {
		return resolveTo(map[string]string{"mod": filepath.Join(keptDir(t), "mod"), "build": filepath.Join(keptDir(t), "gocache")})
	}
	check := func(t *testing.T, notes []string) {
		t.Helper()
		if !slices.Contains(notes, want) {
			t.Errorf("notes = %q, want %q", notes, want)
		}
		if slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "go/build is not mounted") }) {
			t.Errorf("notes = %q, want no note for the mounted build cache", notes)
		}
	}
	t.Run("clone", func(t *testing.T) {
		f := newDockerFixture(t)
		f.m = cacheMakerWith(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker,
			resolve(), []ecosystem.Ecosystem{shippedEcosystem(t, "go", noOverlay)}, nil)
		made, err := f.m.Make(context.Background(), goRequest(f.ws))
		if err != nil {
			t.Fatal(err)
		}
		check(t, made.Notes)
	})
	t.Run("rw", func(t *testing.T) {
		g := testGit(t)
		root := t.TempDir()
		app, _ := rwFixtureRepo(t, g, root)
		m := cacheMakerWith(t, g, filepath.Join(root, "state"), filepath.Join(root, "lock"), newFakeDocker(),
			resolve(), []ecosystem.Ecosystem{shippedEcosystem(t, "go", noOverlay)}, nil)
		req := goRequest(app)
		req.Mode = agentworkspace.ModeRW
		made, err := m.Make(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		check(t, made.Notes)
	})
}

// TestMakeMountsACargoCacheUnderATmpfsAtItsHome: cargo's caches sit under CARGO_HOME,
// which the image may not have. The home gets a 1777 tmpfs before the caches mounted
// under it, and CARGO_HOME keeps its offline value: the caches' places are below it.
func TestMakeMountsACargoCacheUnderATmpfsAtItsHome(t *testing.T) {
	registry, gitDir := keptDir(t), filepath.Join(keptDir(t), "git")
	f := newDockerFixture(t)
	f.m = cacheMakerWith(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker,
		resolveTo(map[string]string{"registry": registry, "git": gitDir}),
		[]ecosystem.Ecosystem{shippedEcosystem(t, "cargo", nil)}, nil)
	req := makeRequest(f.ws)
	req.Ecosystems = []string{"cargo"}
	if _, err := f.m.Make(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	home := placeHome + "/.cargo"
	reg := cacheNamed(t, mf.Caches, "registry")
	if reg.PlacePath != home+"/registry" || reg.Under != "registry" || reg.Volume == "" {
		t.Fatalf("registry cache = %+v, want an overlay under %s/registry", reg, home)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	tmpfs := argvAt(run, "--tmpfs", home+":exec,mode=1777")
	mount := argvAt(run, "--mount", "type=volume,src="+reg.Volume+",dst="+home+"/registry,volume-nocopy")
	if tmpfs < 0 || mount < 0 || tmpfs > mount {
		t.Errorf("the tmpfs at %s is at %d, the registry's mount at %d; want the tmpfs first: %s", home, tmpfs, mount, run)
	}
	if argvAt(run, "-e", "CARGO_HOME="+home) < 0 {
		t.Errorf("CARGO_HOME is not the home: %s", run)
	}
	if argvAt(run, "-e", "CARGO_HOME="+home+"/registry") >= 0 {
		t.Errorf("CARGO_HOME names a cache's place: %s", run)
	}
}

// TestMakeFailsBeforeAnyContainerWhenAVariableConflicts: the maker's environment sets
// GOPROXY to something other than go's offline value. Make fails, naming the variable
// and both sources, before any container is made.
func TestMakeFailsBeforeAnyContainerWhenAVariableConflicts(t *testing.T) {
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	f := newDockerFixture(t)
	f.m = cacheMakerWith(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker,
		resolveTo(map[string]string{"mod": mod, "build": build}),
		[]ecosystem.Ecosystem{goEcosystem(t, nil)}, []string{"GOPROXY=https://proxy.golang.org"})
	_, err := f.m.Make(context.Background(), goRequest(f.ws))
	if err == nil {
		t.Fatal("Make succeeded over a conflicting GOPROXY")
	}
	for _, want := range []string{"GOPROXY", "the maker's environment", "ecosystem go"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
	requireCalls(t, f.docker, "run -d --init", false)
}

// TestEnvNamesAgreeWithTheMakersEnvironment: a maker environment that sets a variable
// to the value a cache or ecosystem sets is no conflict, and the variable is given
// once.
func TestEnvNamesAgreeWithTheMakersEnvironment(t *testing.T) {
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	f := newDockerFixture(t)
	f.m = cacheMakerWith(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker,
		resolveTo(map[string]string{"mod": mod, "build": build}),
		[]ecosystem.Ecosystem{goEcosystem(t, nil)}, []string{"GOPROXY=off"})
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	run := requireCalls(t, f.docker, "run -d --init", true)[0]
	if n := strings.Count(run, "GOPROXY="); n != 1 {
		t.Errorf("GOPROXY is given %d times, want once: %s", n, run)
	}
}
