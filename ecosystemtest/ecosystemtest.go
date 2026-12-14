// Package ecosystemtest is the conformance table every ecosystem.Ecosystem
// holds to, like workspacetest for a Workspace. It takes the isolated place and
// the fetch runner as parameters, so it holds no kind of place either: a
// container is one Place, a fake is another. The table runs offline with the
// fakes in this package; real containers run it under the docker build tag in a
// later stage.
//
// The rules it checks, in a place with no network:
//   - with a warm cache, the build succeeds;
//   - with a cold cache, the build fails fast: it does not hang and does not
//     reach the network;
//   - after a fetch and the after-fetch step, the build succeeds;
//   - nothing writes a shared cache, and no run reaches the network.
//
// A real runner gives each Command a place in which ProjectDir is bind-mounted as
// the project, each Mounted.Dir is mounted at Mounted.Place (read-only when
// Shared, and as an overlay over Dir when Overlay, so the tool may write in the
// place and never writes the host copy), Env is set, HOME is Home, created, and the command runs in Dir with no
// network. The offline variables arrive with {home} already expanded to Home, so
// a runner expands nothing.
//
// A cache whose directory is a command (go's module cache, npm's cache) has no
// place of its own in the config, so when it has an Env variable the table keeps
// it under Home at .cache/ecosystemtest/<cache name> and sets that variable to
// the place in Command.Env, replacing an offline value of the same name. A cache
// with neither an Env nor a place keeps an empty Place.
//
// The after-fetch and build commands mount each cache the fetch filled from the
// directory it staged, so the table tests the fetch's caches, not a copy of them.
// A recipe need not fill every cache its ecosystem names (Go's build cache, uv's
// interpreters), so a cache whose staged directory is empty or absent keeps its
// warm copy from Case.Caches. A real maker ingests the staged files over the
// existing cache; the table gives the staged files alone, which is stricter.
package ecosystemtest

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// defaultHome is the home a Case gives the place when it names none.
const defaultHome = "/home/user"

// Place is an isolated place with no network that the table runs commands in.
// Run runs c in it and reports how the command ended. An error means the command
// could not run at all, which the table reports as a failure.
type Place interface {
	Run(ctx context.Context, c Command) (Outcome, error)
}

// Command is one run in a place.
type Command struct {
	// Argv is the command, run without a shell.
	Argv []string
	// Dir is the directory of the project the command runs in, "." for the root.
	Dir string
	// Env are the ecosystem's offline variables, as NAME=value, with {home}
	// already expanded to Home, and with the variable of each command-directory
	// cache set to that cache's Place (see Mounted.Place). Nothing else of the
	// host reaches the place.
	Env []string
	// Home is the home directory the place gives: HOME in the place, which a
	// runner creates.
	Home string
	// Project is the project as the place holds it.
	Project fs.FS
	// ProjectDir is a host directory holding the same project as Project, so a
	// runner can bind-mount it. For the commands of a fetch it is the fetched
	// directory.
	ProjectDir string
	// Caches are the ecosystem's caches, each in the state the run needs.
	Caches []Mounted
}

// Mounted is one of an ecosystem's caches as a place holds it.
type Mounted struct {
	// Name is the cache's name.
	Name string
	// Env is the variable the cache's path is set to, "" when none.
	Env string
	// Access is how the place may use it: a Shared cache is mounted read-only,
	// or as an overlay when Overlay.
	Access ecosystem.Access
	// Overlay reports that a Shared cache is mounted as an overlay over Dir: the
	// tool writes into it in the place, and the host copy is never written.
	Overlay bool
	// Warm reports whether the cache holds what a build needs.
	Warm bool
	// Dir is the host directory holding the cache: a warm copy the caller gives
	// in Case.Caches when Warm, and a new empty directory when not.
	Dir string
	// Place is where the place sees the cache: the place's home joined with the
	// cache's Under, or the cache's literal directory. A cache whose directory is
	// a command has no such path, since the table does not run the command on the
	// host: when it has an Env variable its Place is Home joined with
	// .cache/ecosystemtest/<Name>, and Env is set to that Place in Command.Env.
	// Any other cache's Place is "".
	Place string
}

// Outcome is how a command in a place ended.
type Outcome struct {
	// Exit is the command's exit status.
	Exit int
	// Output is the command's output, for a failure's message.
	Output string
	// Network reports that the command reached the network.
	Network bool
	// Wrote names the shared caches the command wrote. It must be empty.
	Wrote []string
}

// Case is what a project and its build are for one table run.
type Case struct {
	// Project is a project the ecosystem recognises, with the manifests its
	// fetch starts from.
	Project fs.FS
	// Build is the command that builds the project, run in the place.
	Build []string
	// Add are the packages the fetch adds, or none to resolve.
	Add []string
	// Head gives the project's content at HEAD for the fetch's diff. Nil means
	// none is committed.
	Head fetch.Head
	// ColdLimit bounds a cold build. It is one minute when zero.
	ColdLimit time.Duration
	// Home is the home directory the place gives, which must be absolute. It is
	// "/home/user" when empty.
	Home string
	// Caches names, by cache name, a host directory holding a WARM copy of that
	// cache, which a real runner's caller prepares. A warm run mounts it; a cache
	// it does not name has an empty Dir. The fetch subtest's after-fetch and build
	// commands do not use it for a cache the fetch filled: they mount the fetch's
	// staged directory, and use this only for a cache the fetch did not name.
	Caches map[string]string
}

// Run runs the conformance table for eco in place, with fetchRunner for its
// fetch. Each rule is a subtest, named after it.
func Run(t *testing.T, eco ecosystem.Ecosystem, place Place, fetchRunner fetch.Runner, c Case) {
	t.Helper()
	if len(c.Build) == 0 {
		t.Fatal("ecosystemtest: the case has no build command")
	}
	if c.ColdLimit == 0 {
		c.ColdLimit = time.Minute
	}
	home := c.Home
	if home == "" {
		home = defaultHome
	}
	if !path.IsAbs(home) {
		t.Fatalf("ecosystemtest: the case's home %q: want an absolute path", home)
	}
	offline := expandedOffline(t, eco, home)
	caches := eco.Caches()
	env := envList(variables(caches, offline, home))
	// command is an argv in the project, run with the offline variables and home,
	// the caches in the state warm says, each warm one mounted from copies. A fresh
	// host copy of the project is its ProjectDir unless dir names one.
	command := func(t *testing.T, argv []string, project fs.FS, dir string, warm bool, copies map[string]string) Command {
		t.Helper()
		if dir == "" {
			dir = projectCopy(t, project)
		}
		return Command{
			Argv:       argv,
			Dir:        ".",
			Env:        env,
			Home:       home,
			Project:    project,
			ProjectDir: dir,
			Caches:     mounts(t, caches, offline, home, copies, warm),
		}
	}

	t.Run("warm cache builds", func(t *testing.T) {
		out := runIn(context.Background(), t, place, command(t, c.Build, c.Project, "", true, c.Caches))
		if out.Exit != 0 {
			t.Fatalf("the build with a warm cache exited %d:\n%s", out.Exit, out.Output)
		}
	})

	t.Run("cold cache fails fast", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), c.ColdLimit)
		defer cancel()
		start := time.Now()
		out := runIn(ctx, t, place, command(t, c.Build, c.Project, "", false, c.Caches))
		if err := ctx.Err(); err != nil {
			t.Fatalf("the build with a cold cache did not end within %s: %v", c.ColdLimit, err)
		}
		if out.Exit == 0 {
			t.Fatalf("the build with a cold cache succeeded; a cold place must not build")
		}
		if d := time.Since(start); d > c.ColdLimit {
			t.Fatalf("the build with a cold cache took %s", d)
		}
	})

	t.Run("fetch then after-fetch builds", func(t *testing.T) {
		req, err := eco.Dependencies(".", c.Add)
		if err != nil {
			t.Fatalf("Dependencies: %v", err)
		}
		work := filepath.Join(t.TempDir(), "work")
		if err := os.Mkdir(work, 0o700); err != nil {
			t.Fatal(err)
		}
		// Prepare takes an *os.Root, so the project is copied to a host directory first.
		src := t.TempDir()
		if err := copyFS(c.Project, src); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(src)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		prep, err := fetch.Prepare(root, req, c.Head, work, fetch.Options{})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		dst := t.TempDir()
		if err := copyFS(c.Project, dst); err != nil {
			t.Fatal(err)
		}
		out, err := fetch.Fetch(context.Background(), prep, fetchRunner, dst)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if out.Run.Failed != "" {
			t.Fatalf("the fetch's command %q exited %d:\n%s", out.Run.Failed, out.Run.Exit, out.Run.Output)
		}
		// The caches the fetch filled are the directories it staged, which the place
		// is given warm, as the maker brings them in. A cache the request does not
		// name, or whose staged directory is empty, keeps its warm copy from c.Caches.
		staged := map[string]string{}
		maps.Copy(staged, c.Caches)
		for _, name := range req.Caches {
			dir := filepath.Join(out.Staging, name)
			// Lstat first, so a FIFO the fetch left in place of a directory is
			// never opened.
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
				continue
			}
			if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
				staged[name] = dir
			}
		}
		placed := fs.FS(os.DirFS(dst))
		for _, argv := range eco.AfterFetch() {
			r := runIn(context.Background(), t, place, command(t, argv, placed, dst, true, staged))
			if r.Exit != 0 {
				t.Fatalf("after-fetch %v exited %d:\n%s", argv, r.Exit, r.Output)
			}
		}
		r := runIn(context.Background(), t, place, command(t, c.Build, placed, dst, true, staged))
		if r.Exit != 0 {
			t.Fatalf("the build after the fetch exited %d:\n%s", r.Exit, r.Output)
		}
	})
}

// runIn runs c in place under ctx, and holds the run to the rules every run
// keeps: no network, and no write to a shared cache.
func runIn(ctx context.Context, t *testing.T, place Place, c Command) Outcome {
	t.Helper()
	out, err := place.Run(ctx, c)
	if err != nil {
		t.Fatalf("the place could not run %v: %v", c.Argv, err)
	}
	if out.Network {
		t.Errorf("%v reached the network from the place", c.Argv)
	}
	if len(out.Wrote) > 0 {
		t.Errorf("%v wrote the shared cache(s) %v", c.Argv, out.Wrote)
	}
	return out
}

// expandedOffline is eco's offline variables with each {home} expanded to home,
// the place's home. It fails the test when a value cannot be expanded.
func expandedOffline(t *testing.T, eco ecosystem.Ecosystem, home string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for k, v := range eco.Offline() {
		x, err := ecosystem.ExpandHome(v, home)
		if err != nil {
			t.Fatalf("offline variable %s=%q: %v", k, v, err)
		}
		out[k] = x
	}
	return out
}

// mounts is caches in the state a run needs. A warm cache's Dir is its host copy
// from copies, by name; a cold one's Dir is a new empty directory of t. The Place
// of each is worked out from the expanded offline variables and home.
func mounts(t *testing.T, caches []ecosystem.Cache, offline map[string]string, home string, copies map[string]string, warm bool) []Mounted {
	t.Helper()
	var out []Mounted
	for _, c := range caches {
		m := Mounted{Name: c.Name, Env: c.Env, Access: c.Access, Overlay: c.Overlay, Warm: warm, Place: placeOf(c, offline, home)}
		if warm {
			m.Dir = copies[c.Name]
		} else {
			m.Dir = t.TempDir()
		}
		out = append(out, m)
	}
	return out
}

// placeOf is where the place sees a cache: for one mounted under a home, the
// home's expanded value joined with Under; for one with a literal directory, that
// directory; for one whose directory is a command and that has an Env variable, a
// directory under home, which variables sets that variable to. It is "" for any
// other cache, and for a home that is not absolute.
func placeOf(c ecosystem.Cache, offline map[string]string, home string) string {
	switch {
	case c.Under != "":
		h := offline[c.Env]
		if !path.IsAbs(h) {
			return ""
		}
		return path.Join(h, c.Under)
	case c.Dir.Path != "":
		return c.Dir.Path
	case c.Env != "":
		return path.Join(home, ".cache", "ecosystemtest", c.Name)
	}
	return ""
}

// variables is the offline variables with each command-directory cache's variable
// set to its place, which replaces an offline value of the same name. A cache is
// one of these when it has an Env variable and neither Under nor a literal
// directory; its place is placeOf's, under home.
func variables(caches []ecosystem.Cache, offline map[string]string, home string) map[string]string {
	out := maps.Clone(offline)
	for _, c := range caches {
		if c.Under == "" && c.Dir.Path == "" && c.Env != "" {
			out[c.Env] = placeOf(c, offline, home)
		}
	}
	return out
}

// projectCopy is a new host directory holding the project, for a run to bind-mount.
func projectCopy(t *testing.T, project fs.FS) string {
	t.Helper()
	dir := t.TempDir()
	if err := copyFS(project, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// envList is a variables map as NAME=value, sorted by name.
func envList(env map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

// copyFS writes the regular files of fsys under dst, a host directory that
// exists, keeping their relative paths. Links and other files are skipped.
func copyFS(fsys fs.FS, dst string) error {
	return fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(name))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("copy %s: %w", name, err)
		}
		return os.WriteFile(target, b, 0o644)
	})
}
