package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// cacheResolver is the seam Make resolves a cache's host directory through.
type cacheResolver = func(context.Context, ecosystem.Cache, ecosystem.ResolveOptions) (ecosystem.CacheLocation, error)

// resolveTo is a resolver that gives each cache named in dirs its directory,
// keyed by the cache's name. A directory that does not exist is Missing. A cache
// named in no dirs fails as a command that printed nothing does.
func resolveTo(dirs map[string]string) cacheResolver {
	return func(_ context.Context, c ecosystem.Cache, _ ecosystem.ResolveOptions) (ecosystem.CacheLocation, error) {
		p, ok := dirs[c.Name]
		if !ok {
			return ecosystem.CacheLocation{}, fmt.Errorf("cache %q: %w: no directory is given for it", c.Name, ecosystem.ErrCacheCommand)
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return ecosystem.CacheLocation{Path: r}, nil
		}
		return ecosystem.CacheLocation{Path: filepath.Clean(p), Missing: true}, nil
	}
}

// keptDir is a directory a test makes for a cache's host side, resolved. It is
// under the package's own directory, not under /tmp: a cache whose place is in
// /tmp is refused, and a command's cache is seen at the path the host gives it.
// It is removed when the test ends.
func keptDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", "caches-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// cacheMakerIn is a DockerMaker over the fake docker d, with the go ecosystem,
// its state and lock directories given, its caches resolved by resolve and a
// fetch runner that must not run.
func cacheMakerIn(t *testing.T, g *Git, state, lock string, d container.Docker, resolve cacheResolver) *DockerMaker {
	t.Helper()
	m, err := NewDocker(DockerOptions{
		StateDir: state, LockDir: lock, User: currentUser(), Docker: d, Git: g,
		Ecosystems:   []ecosystem.Ecosystem{goEcosystem(t, nil)},
		FetchRunner:  noFetch(new(int)),
		ResolveCache: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// cacheFixture is a dockerFixture over the repositories a and b whose maker has
// the go ecosystem and resolves its caches by resolve.
func cacheFixture(t *testing.T, resolve cacheResolver) *dockerFixture {
	t.Helper()
	f := newDockerFixture(t)
	f.m = cacheMakerIn(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker, resolve)
	return f
}

// goRequest is makeRequest over loc with the go ecosystem named.
func goRequest(loc string) agentworkspace.MakeRequest {
	req := makeRequest(loc)
	req.Ecosystems = []string{"go"}
	return req
}

// cacheNamed is the record of the cache name in caches, or fails the test.
func cacheNamed(t *testing.T, caches []ManifestCache, name string) ManifestCache {
	t.Helper()
	for _, c := range caches {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no cache %q in the manifest: %+v", name, caches)
	return ManifestCache{}
}

// TestMakeRecordsTheGoCachesApartFromItsMounts makes a clone-mode place that names
// go. Its module cache is a present shared directory, read as an overlay, and its
// build cache is a directory that does not exist yet. Each is recorded with its
// host directory and the place it is seen at, and neither is among the mounts.
func TestMakeRecordsTheGoCachesApartFromItsMounts(t *testing.T) {
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": build}))
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if len(mf.Caches) != 2 {
		t.Fatalf("caches = %+v, want the go module and build caches", mf.Caches)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")
	if gomod.Volume == "" {
		t.Errorf("mod cache has no overlay volume: %+v", gomod)
	}
	gomod.Volume = ""
	want := ManifestCache{Ecosystem: "go", Name: "mod", Access: "shared", Overlay: true, HostDir: mod, PlacePath: mod, Env: "GOMODCACHE"}
	if gomod != want {
		t.Errorf("mod cache = %+v, want %+v", gomod, want)
	}
	gobuild := cacheNamed(t, mf.Caches, "build")
	if gobuild.Dir == "" {
		t.Errorf("build cache has no directory of the place's: %+v", gobuild)
	}
	gobuild.Dir = ""
	want = ManifestCache{Ecosystem: "go", Name: "build", Access: "per-place", HostDir: build, HostMissing: true, PlacePath: build, Env: "GOCACHE"}
	if gobuild != want {
		t.Errorf("build cache = %+v, want %+v", gobuild, want)
	}
	// The manifest's Mounts never hold a cache: the container's mounts of them are
	// made by makeCaches and kept out of the record a rerun reads.
	for _, c := range mf.Caches {
		for _, mt := range mf.Mounts {
			if mt.Source == c.HostDir || mt.Target == c.PlacePath {
				t.Errorf("cache %s is among the mounts: %+v", c.Name, mt)
			}
		}
	}
}

// TestMakeSkipsACacheItMayNotMount makes a clone-mode place whose module cache
// resolves to a directory the place may not have. Make succeeds, the cache is
// recorded with the reason it is skipped, and no mount is made for it.
func TestMakeSkipsACacheItMayNotMount(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mod is the module cache's host directory, set up by the case.
		mod func(t *testing.T, f *dockerFixture) string
		// resolve, when set, replaces the directory: the resolver refuses or fails.
		resolve cacheResolver
		want    string
	}{
		{name: "inside the location", mod: func(t *testing.T, f *dockerFixture) string {
			return filepath.Join(f.ws, "cache")
		}, want: "overlaps the location"},
		{name: "the state directory itself", mod: func(t *testing.T, f *dockerFixture) string {
			return f.state
		}, want: "overlaps the state directory"},
		{name: "the home directory", mod: func(t *testing.T, f *dockerFixture) string {
			home := t.TempDir()
			t.Setenv("HOME", home)
			return home
		}, want: "home directory"},
		{name: "the root", mod: func(t *testing.T, f *dockerFixture) string {
			return string(filepath.Separator)
		}, want: "root"},
		{name: "a credential or a whole home", resolve: func(_ context.Context, c ecosystem.Cache, _ ecosystem.ResolveOptions) (ecosystem.CacheLocation, error) {
			return ecosystem.CacheLocation{}, fmt.Errorf("cache %q: %w", c.Name, ecosystem.ErrCacheRefused)
		}, want: "not a cache"},
		{name: "a command that fails", resolve: func(_ context.Context, c ecosystem.Cache, _ ecosystem.ResolveOptions) (ecosystem.CacheLocation, error) {
			return ecosystem.CacheLocation{}, fmt.Errorf("cache %q: %w", c.Name, ecosystem.ErrCacheCommand)
		}, want: "did not print one absolute directory"},
		{name: "a place in /tmp", mod: func(t *testing.T, f *dockerFixture) string {
			return t.TempDir()
		}, want: "overlaps /tmp"},
		{name: "a place in a system directory", mod: func(t *testing.T, f *dockerFixture) string {
			return "/usr/share/agent-cache"
		}, want: "overlaps the system directory /usr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resolve cacheResolver = tc.resolve
			var f *dockerFixture
			if tc.mod != nil {
				// The fixture is made first, for its state and location; the resolver
				// reads the module directory from it.
				f = newDockerFixture(t)
				mod := tc.mod(t, f)
				resolve = resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")})
				f.m = cacheMakerIn(t, f.g, f.state, filepath.Join(filepath.Dir(f.state), "lock"), f.docker, resolve)
			} else {
				f = cacheFixture(t, resolve)
			}
			if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
				t.Fatalf("Make failed over a skipped cache: %v", err)
			}
			mf, err := ReadManifest(onlyPlace(t, f.state))
			if err != nil {
				t.Fatal(err)
			}
			gomod := cacheNamed(t, mf.Caches, "mod")
			if !strings.Contains(gomod.Skipped, tc.want) {
				t.Errorf("mod cache skipped = %q, want a reason with %q", gomod.Skipped, tc.want)
			}
			for _, mt := range mf.Mounts {
				if mt.Source == gomod.HostDir && gomod.HostDir != "" {
					t.Errorf("a skipped cache is mounted: %+v", mt)
				}
			}
		})
	}
}

// TestMakeSkipsACacheInsideAnotherCachesPlace: the build cache's place lies under
// the module cache's place, so the build cache is recorded as skipped and the
// module cache is kept.
func TestMakeSkipsACacheInsideAnotherCachesPlace(t *testing.T) {
	mod := keptDir(t)
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": filepath.Join(mod, "gocache")}))
	if _, err := f.m.Make(context.Background(), goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if got := cacheNamed(t, mf.Caches, "mod").Skipped; got != "" {
		t.Errorf("mod cache skipped: %s", got)
	}
	if got := cacheNamed(t, mf.Caches, "build").Skipped; !strings.Contains(got, "overlaps another cache's place") {
		t.Errorf("build cache skipped = %q, want the overlap with mod's place", got)
	}
}

// TestMakeInRWModeRecordsTheCaches makes an rw-mode place over the fixture's
// repository app with the go ecosystem named. Its caches are recorded as in clone
// mode and are not among the mounts.
func TestMakeInRWModeRecordsTheCaches(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	mod := keptDir(t)
	d := newFakeDocker()
	m := cacheMakerIn(t, g, filepath.Join(root, "state"), filepath.Join(root, "lock"), d,
		resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")}))
	req := goRequest(app)
	req.Mode = agentworkspace.ModeRW
	if _, err := m.Make(ctx, req); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, filepath.Join(root, "state")))
	if err != nil {
		t.Fatal(err)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")
	if gomod.Skipped != "" || gomod.HostDir != mod || gomod.PlacePath != mod {
		t.Errorf("mod cache = %+v, want it recorded at %s", gomod, mod)
	}
	if gobuild := cacheNamed(t, mf.Caches, "build"); !gobuild.HostMissing || gobuild.Skipped != "" {
		t.Errorf("build cache = %+v, want a missing host directory recorded", gobuild)
	}
	run := requireCalls(t, d, "run -d --init", true)[0]
	for _, mt := range rwMounts(run) {
		// The module cache is mounted as its overlay volume, never as its host directory.
		if mt.src == mod || (mt.dst == mod && !strings.Contains(mt.src, "-ov-")) {
			t.Errorf("the module cache's host directory is mounted: %+v", mt)
		}
	}
}

// TestARerunHasNoCacheMount makes a clone-mode place whose module cache is
// recorded, then builds the rerun's one-shot from the manifest. The one-shot mounts
// none of the caches, by its host directory or its place.
func TestARerunHasNoCacheMount(t *testing.T) {
	ctx := context.Background()
	mod := keptDir(t)
	f := cacheFixture(t, resolveTo(map[string]string{"mod": mod, "build": filepath.Join(keptDir(t), "gocache")}))
	if _, err := f.m.Make(ctx, goRequest(f.ws)); err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if gomod := cacheNamed(t, mf.Caches, "mod"); gomod.Skipped != "" || gomod.HostDir != mod {
		t.Fatalf("mod cache = %+v, want it recorded for the rerun to refuse", gomod)
	}
	ex, _, err := f.m.oneShotOf(ctx, mf.ID, &mf)
	if err != nil {
		t.Fatal(err)
	}
	one, ok := ex.(oneShot)
	if !ok {
		t.Fatalf("the rerun is %T, want a oneShot", ex)
	}
	if len(one.cfg.Mounts) == 0 {
		t.Fatal("the rerun mounts nothing, so it does not show the location is there")
	}
	for _, c := range mf.Caches {
		for _, mt := range one.cfg.Mounts {
			if mt.Source == c.HostDir || mt.Target == c.PlacePath {
				t.Errorf("the rerun mounts cache %s: %+v", c.Name, mt)
			}
		}
	}
}

// TestPlaceRefusalNamesEachPlaceRule checks the place-side rules directly, with
// the container paths a cache may be seen at.
func TestPlaceRefusalNamesEachPlaceRule(t *testing.T) {
	plan := cachePlan{mounts: []container.Mount{{Source: "/host/ws", Target: "/opt/ws"}}}
	for _, tc := range []struct {
		place string
		want  string
	}{
		{"/home/agent/go/pkg/mod", ""},
		{"/opt/cache", ""},
		{"/home/agent", "holds the place's home"},
		{"/home", "holds the place's home"},
		{"/", "the root"},
		{"/tmp", "overlaps /tmp"},
		{"/tmp/cache", "overlaps /tmp"},
		{"/usr/local/go", "overlaps the system directory /usr"},
		{"/opt/ws/cache", "overlaps the place's mount at /opt/ws"},
	} {
		got := placeRefusal(tc.place, plan)
		if tc.want == "" && got != "" {
			t.Errorf("placeRefusal(%s) = %q, want it allowed", tc.place, got)
		}
		if tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("placeRefusal(%s) = %q, want a reason with %q", tc.place, got, tc.want)
		}
	}
}
