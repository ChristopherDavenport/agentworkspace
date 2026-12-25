package checkout

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// afterFetchMarker is the after-fetch step the staged-cache tests give the go
// ecosystem: a command whose joined arguments name it, so a test can tell it ran.
const afterFetchMarker = "after-fetch-step"

// stagesGoCache is a fetch runner that brings go.sum back and stages one file in
// the module cache, mod/pkg/f.txt, as a fetch's runner does for the caches it names.
func stagesGoCache(t *testing.T) fetch.Runner {
	t.Helper()
	return fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Input, "go.sum"), "fetched\n")
		writeFile(t, filepath.Join(job.Staging, "mod", "pkg", "f.txt"), "fetched")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
}

// stagedCacheFixture is a dockerFixture over the repositories a and b whose maker
// holds the go ecosystem, changed by change, with its after-fetch step set to
// afterFetchMarker. Its mod cache resolves to a kept directory and its build cache
// to a directory that does not exist yet; its fetch runs through runner. The go.sum
// of a is committed, so the fetch's bring-back of it is a change.
func stagedCacheFixture(t *testing.T, runner fetch.Runner, change func(*ecosystem.Config)) *dockerFixture {
	t.Helper()
	f := newDockerFixture(t)
	mod, build := keptDir(t), filepath.Join(keptDir(t), "gocache")
	eco := goEcosystem(t, func(c *ecosystem.Config) {
		c.AfterFetch = [][]string{{"echo", afterFetchMarker}}
		if change != nil {
			change(c)
		}
	})
	m, err := NewDocker(DockerOptions{
		StateDir:     f.state,
		LockDir:      filepath.Join(filepath.Dir(f.state), "lock"),
		User:         currentUser(),
		Docker:       f.docker,
		Git:          f.g,
		Ecosystems:   []ecosystem.Ecosystem{eco},
		FetchRunner:  runner,
		ResolveCache: resolveTo(map[string]string{"mod": mod, "build": build}),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	commit(t, f.g, filepath.Join(f.ws, "a"), "go.sum", "start\n")
	return f
}

// keptCaches is a cache resolver that gives every cache a directory of its own,
// kept for the test, so each one is present on the host and mounted in the place.
func keptCaches(t *testing.T) cacheResolver {
	return func(_ context.Context, c ecosystem.Cache, _ ecosystem.ResolveOptions) (ecosystem.CacheLocation, error) {
		return ecosystem.CacheLocation{Path: keptDir(t)}, nil
	}
}

// fetchedCache is the result of the cache named name among caches, or fails the test.
func fetchedCache(t *testing.T, caches []agentworkspace.FetchCache, name string) agentworkspace.FetchCache {
	t.Helper()
	for _, c := range caches {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no result for cache %q in %+v", name, caches)
	return agentworkspace.FetchCache{}
}

// tarOf reads the tar stream a cache's in-place step was given, as name to content.
func tarOf(t *testing.T, stream []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(stream))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("the cache's input is not a tar stream: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = string(body)
	}
}

// scratchLeftovers is the fetch work directories left in the place's scratch.
func scratchLeftovers(t *testing.T, state string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(onlyPlace(t, state), scratchDir, "fetch-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// TestDockerFetchBringsAStagedCacheIntoThePlace: a fetch that stages the module
// cache runs the in-place step in the place, from /, with the cache's place path
// and a token, and gives it the cache's tar on standard input. The step runs before
// the after-fetch step, the cache's result says what it brought, and no work
// directory is left behind.
func TestDockerFetchBringsAStagedCacheIntoThePlace(t *testing.T) {
	f := stagedCacheFixture(t, stagesGoCache(t), nil)
	id := makeWithEcosystem(t, f, "go")
	f.docker.capture = "umask 022"

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" || !slices.Equal(res.Files, []string{"a/go.sum"}) {
		t.Fatalf("Fetch = %+v, want ran, nothing failed, and a/go.sum brought", res)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	gomod := cacheNamed(t, mf.Caches, "mod")

	// The fetch names mod and build. mod brought two entries, the pkg directory and
	// its file, 7 bytes; build is writable with nothing staged, so it brought none.
	mod := fetchedCache(t, res.Caches, "mod")
	if mod.Err != "" || mod.Brought != 2 || mod.Bytes != int64(len("fetched")) {
		t.Errorf("mod cache = %+v, want two entries and 7 bytes brought", mod)
	}
	if build := fetchedCache(t, res.Caches, "build"); build.Err != "" || build.Brought != 0 {
		t.Errorf("build cache = %+v, want no error and nothing brought", build)
	}

	ingest := requireCalls(t, f.docker, "umask 022", true)[0]
	if argvAt(ingest, "-w", "/") < 0 {
		t.Errorf("the in-place step does not run from /: %s", ingest)
	}
	if !strings.Contains(ingest, " "+gomod.PlacePath+" ") {
		t.Errorf("the in-place step lacks the cache's place path %s: %s", gomod.PlacePath, ingest)
	}
	at, after := f.docker.indexOf("umask 022"), f.docker.indexOf(afterFetchMarker)
	if at < 0 || after < 0 || after < at {
		t.Errorf("the in-place step ran at call %d and the after-fetch step at %d, want the step first", at, after)
	}

	// build brought nothing, so only mod's in-place step ran.
	if len(f.docker.inputs) != 1 {
		t.Fatalf("the captured inputs = %d, want one in-place step: mod's, build has nothing staged", len(f.docker.inputs))
	}
	entries := tarOf(t, f.docker.inputs[0])
	if !strings.HasSuffix(entries["entries"], " pkg/f.txt\n") {
		t.Errorf("the cache's entries = %q, want pkg/f.txt listed", entries["entries"])
	}
	if entries["data/pkg/f.txt"] != "fetched" {
		t.Errorf("data/pkg/f.txt = %q, want the staged content", entries["data/pkg/f.txt"])
	}
	if left := scratchLeftovers(t, f.state); len(left) != 0 {
		t.Errorf("the fetch left work directories behind: %v", left)
	}
}

// TestDockerFetchStopsWhenTheImageHasNoTar: the in-place step exits 3, so the
// image has no tar. The fetch keeps the files it brought, names the cause, runs no
// after-fetch step, and leaves no work directory.
func TestDockerFetchStopsWhenTheImageHasNoTar(t *testing.T) {
	f := stagedCacheFixture(t, stagesGoCache(t), nil)
	f.docker.rules = append([]fakeRule{{has: "umask 022", exit: ingestNoTar}}, f.docker.rules...)
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Failed, "no tar") {
		t.Errorf("Failed = %q, want the image with no tar named", res.Failed)
	}
	if !slices.Equal(res.Files, []string{"a/go.sum"}) {
		t.Errorf("Files = %v, want the brought file kept", res.Files)
	}
	if mod := fetchedCache(t, res.Caches, "mod"); mod.Err != "the image has no tar" {
		t.Errorf("mod cache = %+v, want its Err naming the missing tar", mod)
	}
	requireCalls(t, f.docker, "umask 022", true)
	requireCalls(t, f.docker, afterFetchMarker, false)
	if left := scratchLeftovers(t, f.state); len(left) != 0 {
		t.Errorf("the fetch left work directories behind: %v", left)
	}
}

// TestDockerFetchRefusesAReadOnlyStagedCache: a cache the place mounts read-only is
// not brought in. A shared cache with no overlay is a read-only bind, so the fetch
// names the cache as read-only, fails, keeps its files, runs no in-place step and no
// after-fetch step, and leaves no work directory. (A Fallback overlay cannot reach a
// fetch: Make refuses overlays on a rootless docker in a clone-mode place.)
func TestDockerFetchRefusesAReadOnlyStagedCache(t *testing.T) {
	f := stagedCacheFixture(t, stagesGoCache(t), func(c *ecosystem.Config) {
		c.Caches = slices.Clone(c.Caches)
		for i := range c.Caches {
			if c.Caches[i].Name == "mod" {
				c.Caches[i].Overlay = false
			}
		}
	})
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != "bringing caches in: the cache is read-only in this place" {
		t.Errorf("Failed = %q, want the read-only cache named", res.Failed)
	}
	if mod := fetchedCache(t, res.Caches, "mod"); mod.Err != "the cache is read-only in this place" {
		t.Errorf("mod cache = %+v, want its Err naming read-only", mod)
	}
	if !slices.Equal(res.Files, []string{"a/go.sum"}) {
		t.Errorf("Files = %v, want the brought file kept", res.Files)
	}
	requireCalls(t, f.docker, "umask 022", false)
	requireCalls(t, f.docker, afterFetchMarker, false)
	if left := scratchLeftovers(t, f.state); len(left) != 0 {
		t.Errorf("the fetch left work directories behind: %v", left)
	}
}

// TestDockerFetchBringsAWritableCacheAndNotesAReadOnlyOne: the uv ecosystem's cache
// is shared with an overlay, so it is writable, and its python cache is shared with
// no overlay, so it is read-only. A fetch that stages only cache brings it in, notes
// python as read-only with nothing staged for it, and fails nothing.
func TestDockerFetchBringsAWritableCacheAndNotesAReadOnlyOne(t *testing.T) {
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Staging, "cache", "f.txt"), "fetched")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := fetchFixture(t, runner, "uv")
	commit(t, f.g, filepath.Join(f.ws, "a"), "uv.lock", "start\n")
	id := makeWithEcosystem(t, f, "uv")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "uv", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != "" {
		t.Fatalf("Failed = %q, want nothing failed", res.Failed)
	}
	cache := fetchedCache(t, res.Caches, "cache")
	if cache.Err != "" || cache.Brought != 1 {
		t.Errorf("cache = %+v, want one entry brought and no error", cache)
	}
	python := fetchedCache(t, res.Caches, "python")
	if python.Err != "" || len(python.Notes) != 1 || !strings.Contains(python.Notes[0], "read-only in this place; nothing was staged for it") {
		t.Errorf("python cache = %+v, want no error and a note that it is read-only with nothing staged", python)
	}
}

// TestDockerFetchNotesACacheThePlaceDoesNotRecord: a place made before its
// ecosystem had the build cache records none. A fetch that stages something for it
// all the same brings the other caches and runs the after-fetch step, and notes
// the cache nothing of was brought.
func TestDockerFetchNotesACacheThePlaceDoesNotRecord(t *testing.T) {
	runner := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		writeFile(t, filepath.Join(job.Staging, "mod", "pkg", "f.txt"), "fetched")
		writeFile(t, filepath.Join(job.Staging, "build", "f.txt"), "fetched")
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
	f := stagedCacheFixture(t, runner, func(c *ecosystem.Config) {
		c.Caches = slices.DeleteFunc(slices.Clone(c.Caches), func(c ecosystem.Cache) bool { return c.Name == "build" })
	})
	id := makeWithEcosystem(t, f, "go")
	// The program is upgraded: its go ecosystem has the build cache.
	f.m.o.Ecosystems = []ecosystem.Ecosystem{goEcosystem(t, func(c *ecosystem.Config) {
		c.AfterFetch = [][]string{{"echo", afterFetchMarker}}
	})}

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("Fetch = %+v, want ran and nothing failed", res)
	}
	if mod := fetchedCache(t, res.Caches, "mod"); mod.Err != "" || mod.Brought != 2 {
		t.Errorf("mod cache = %+v, want two entries brought", mod)
	}
	build := fetchedCache(t, res.Caches, "build")
	if build.Err != "" || build.Brought != 0 || !slices.Equal(build.Notes, []string{"the place was made before this cache was known; nothing of it was brought"}) {
		t.Errorf("build cache = %+v, want no error, nothing brought and the note", build)
	}
	requireCalls(t, f.docker, afterFetchMarker, true)
}

// TestDockerFetchSucceedsWithASkippedCacheNothingStaged: the build cache is not
// mounted (its resolver gives no directory), and the fetch stages nothing in it. The
// fetch succeeds: mod is brought, and build has a note and no error.
func TestDockerFetchSucceedsWithASkippedCacheNothingStaged(t *testing.T) {
	f := stagedCacheFixture(t, stagesGoCache(t), nil)
	f.m.o.ResolveCache = resolveTo(map[string]string{"mod": keptDir(t)})
	id := makeWithEcosystem(t, f, "go")

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "go", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("Fetch = %+v, want ran and nothing failed", res)
	}
	if mod := fetchedCache(t, res.Caches, "mod"); mod.Err != "" || mod.Brought != 2 {
		t.Errorf("mod cache = %+v, want two entries brought", mod)
	}
	build := fetchedCache(t, res.Caches, "build")
	if build.Err != "" || build.Brought != 0 || len(build.Notes) != 1 || !strings.Contains(build.Notes[0], "not mounted in the place") {
		t.Errorf("build cache = %+v, want no error and a note that it is not mounted", build)
	}
}
