//go:build docker

package container

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/ecosystemtest"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// These tests run the ecosystem conformance table on real containers:
// go test -tags docker ./container/ -run DockerEcosystem -timeout 60m. They need
// AGENTWORKSPACE_ECOSYSTEM_IMAGE, an image on the docker host with go, node and
// npm, cargo and rustup, uv, and a uv-managed python under UV_PYTHON_INSTALL_DIR;
// without it they skip. Each language's project is under testdata/ecosystems.

const (
	ecosystemImageEnv   = "AGENTWORKSPACE_ECOSYSTEM_IMAGE"
	ecosystemRuntimeEnv = "AGENTWORKSPACE_ECOSYSTEM_RUNTIME"
	ecosystemHome       = "/home/user"
	ecosystemFetchHome  = "/home/fetch"
	ecosystemWork       = "/work"
)

// ecoSpec is one language's case: the package its fetch adds, its build command,
// and whether its warm place needs the image's uv interpreters. Its project is
// testdata/ecosystems/<name>.
type ecoSpec struct {
	name         string
	add          []string
	build        []string
	interpreters bool
}

var ecosystemSpecs = []ecoSpec{
	{name: "go", add: []string{"github.com/google/uuid@v1.6.0"}, build: []string{"go", "build", "./..."}},
	{name: "npm", add: []string{"ms@2.1.3"}, build: []string{"sh", "-c", "npm install --offline --ignore-scripts && node index.js"}},
	{name: "cargo", add: []string{"itoa@1.0.15"}, build: []string{"cargo", "build", "--offline"}},
	{name: "uv", add: []string{"six==1.17.0"}, build: []string{"uv", "sync", "--offline", "--no-install-workspace"}, interpreters: true},
}

// TestDockerEcosystem runs the table for each shipped language on a container of
// AGENTWORKSPACE_ECOSYSTEM_IMAGE, with the fetch through FetchRunner. Each
// language's warm caches are what a fetch of its package brings, taken from a
// fetch run first; uv's warm place also gets the image's interpreters.
func TestDockerEcosystem(t *testing.T) {
	image := os.Getenv(ecosystemImageEnv)
	if image == "" {
		t.Skipf("%s is unset: name an image on the docker host with go, node and npm, cargo and uv to run the ecosystem table", ecosystemImageEnv)
	}
	runtime := ecosystemRuntime(t)
	shipped, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Minute)
	defer cancel()
	imageEnv, err := ImageEnv(ctx, nil, image)
	if err != nil {
		t.Fatal(err)
	}
	deny, err := HostAddresses()
	if err != nil {
		t.Fatal(err)
	}
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	limits := Limits{CPUs: 4, MemoryBytes: 4 << 30, PIDs: 1024}
	labels := map[string]string{"test": "ecosystem"}
	mode := os.ModePerm | os.ModeSticky
	runner := FetchRunner{
		Config: Config{
			Image:   image,
			Runtime: runtime,
			User:    user,
			Limits:  limits,
			Labels:  labels,
			Tmpfs:   []Tmpfs{{Path: ecosystemFetchHome, Mode: mode}, {Path: "/tmp", Mode: mode}},
			Env:     mergeEnv(imageEnv, []string{"HOME=" + ecosystemFetchHome}),
			Proxy:   &ProxySidecar{Binary: proxyBinary(t), Deny: deny},
		},
		Options: []Option{WithLockDir(t.TempDir())},
	}
	for _, sp := range ecosystemSpecs {
		t.Run(sp.name, func(t *testing.T) {
			cfg, ok := shipped[sp.name]
			if !ok {
				t.Fatalf("the shipped configuration has no %q", sp.name)
			}
			eco, err := ecosystem.FromConfig(sp.name, cfg)
			if err != nil {
				t.Fatal(err)
			}
			place := &containerPlace{
				t: t,
				tmpl: Config{
					Image:   image,
					Runtime: runtime,
					User:    user,
					Name:    "ecosystem-place",
					Network: Network{Mode: NetworkNone},
					Limits:  limits,
					Labels:  labels,
				},
				imageEnv: imageEnv,
				lockDir:  t.TempDir(),
			}
			project := os.DirFS(filepath.Join("testdata", "ecosystems", sp.name))
			caches := warmCaches(t, eco, project, sp.add, runner)
			if sp.interpreters {
				caches["python"] = warmInterpreters(t, place)
			}
			ecosystemtest.Run(t, eco, place, runner, ecosystemtest.Case{
				Project: project,
				Build:   sp.build,
				Add:     sp.add,
				Home:    ecosystemHome,
				Caches:  caches,
			})
		})
	}
}

// ecosystemRuntime is AGENTWORKSPACE_ECOSYSTEM_RUNTIME when set, which docker must
// list; otherwise runsc when docker lists it, else runc.
func ecosystemRuntime(t *testing.T) Runtime {
	t.Helper()
	have := dockerRuntimes(t)
	if v := os.Getenv(ecosystemRuntimeEnv); v != "" {
		switch rt := Runtime(v); rt {
		case RuntimeRunc, RuntimeRunsc, RuntimeKata:
			if !have[v] {
				t.Fatalf("%s=%s, but docker does not list the %s runtime", ecosystemRuntimeEnv, v, v)
			}
			return rt
		}
		t.Fatalf("%s=%q is not runc, runsc or kata", ecosystemRuntimeEnv, v)
	}
	switch {
	case have["runsc"]:
		return RuntimeRunsc
	case have["runc"]:
		return RuntimeRunc
	}
	t.Fatal("docker lists neither the runsc nor the runc runtime")
	return ""
}

// warmCaches are the warm copies of the caches a fetch of add fills: a fetch run
// here, with the table's own steps, so a warm place holds what a fetch brings.
// Each is the fetch's staged directory, which is not written after the fetch. A
// cache the fetch does not fill is left out, and the table gives it an empty
// directory. A failure is reported, and the table still runs, so its own subtests
// name what they could not do.
func warmCaches(t *testing.T, eco ecosystem.Ecosystem, project fs.FS, add []string, runner fetch.Runner) map[string]string {
	t.Helper()
	warm := map[string]string{}
	req, err := eco.Dependencies(".", add)
	if err != nil {
		t.Errorf("warm caches: Dependencies: %v", err)
		return warm
	}
	src := t.TempDir()
	if err := os.CopyFS(src, project); err != nil {
		t.Errorf("warm caches: copying the project: %v", err)
		return warm
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Errorf("warm caches: %v", err)
		return warm
	}
	defer root.Close()
	work := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Errorf("warm caches: %v", err)
		return warm
	}
	prep, err := fetch.Prepare(root, req, nil, work, fetch.Options{})
	if err != nil {
		t.Errorf("warm caches: Prepare: %v", err)
		return warm
	}
	dst := t.TempDir()
	if err := os.CopyFS(dst, project); err != nil {
		t.Errorf("warm caches: copying the project: %v", err)
		return warm
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	out, err := fetch.Fetch(ctx, prep, runner, dst)
	if err != nil {
		t.Errorf("warm caches: Fetch: %v", err)
		return warm
	}
	if out.Run.Failed != "" {
		t.Errorf("warm caches: the fetch's command %q exited %d:\n%s", out.Run.Failed, out.Run.Exit, out.Run.Output)
		return warm
	}
	for _, name := range req.Caches {
		dir := filepath.Join(out.Staging, name)
		// Lstat first, as the table does, so a FIFO is never opened.
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			warm[name] = dir
		}
	}
	return warm
}

// warmInterpreters is a host directory holding the image's uv-managed python
// installs, copied out of the image by a run of the place, which is the warm copy
// of uv's python cache: the image has no python3 on its PATH, only uv's own.
func warmInterpreters(t *testing.T, p *containerPlace) string {
	t.Helper()
	dir := t.TempDir()
	out, err := p.Run(context.Background(), ecosystemtest.Command{
		Argv:       []string{"sh", "-c", `cp -dR --no-preserve=ownership "$UV_PYTHON_INSTALL_DIR/." /work/`},
		Dir:        ".",
		Home:       ecosystemHome,
		ProjectDir: dir,
	})
	if err != nil {
		t.Fatalf("copying the image's uv interpreters: %v", err)
	}
	if out.Exit != 0 {
		t.Fatalf("copying the image's uv interpreters exited %d:\n%s", out.Exit, out.Output)
	}
	return dir
}

// containerPlace is an ecosystemtest.Place: each command is one fresh container
// of the template's image, run with no network, its project bind-mounted at
// /work, its home a tmpfs and its caches mounted as the table gives them.
type containerPlace struct {
	t        *testing.T
	tmpl     Config
	imageEnv []string
	lockDir  string
}

// Run runs c in a fresh container and reports how it ended. Shared caches are
// mounted read-only, or as an overlay over a copy when they are overlays, so the
// host copy is never written; the host trees of the read-only ones are compared
// before and after, and the names of any that changed are Outcome.Wrote.
func (p *containerPlace) Run(ctx context.Context, c ecosystemtest.Command) (ecosystemtest.Outcome, error) {
	project, err := filepath.EvalSymlinks(c.ProjectDir)
	if err != nil {
		return ecosystemtest.Outcome{}, fmt.Errorf("the project directory %s: %w", c.ProjectDir, err)
	}
	mode := os.ModePerm | os.ModeSticky
	cfg := p.tmpl
	cfg.WorkDir = path.Join(ecosystemWork, path.Clean(c.Dir))
	cfg.Env = mergeEnv(p.imageEnv, []string{"HOME=" + c.Home}, c.Env)
	cfg.Mounts = []Mount{{Source: project, Target: ecosystemWork, Role: workspace.RoleProject}}
	cfg.Tmpfs = []Tmpfs{{Path: c.Home, Mode: mode}, {Path: "/tmp", Mode: mode}}
	watched := map[string]string{}
	for _, m := range c.Caches {
		if m.Place == "" {
			continue
		}
		dir := m.Dir
		if dir == "" {
			dir = p.t.TempDir()
		}
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return ecosystemtest.Outcome{}, fmt.Errorf("the cache %s at %s: %w", m.Name, m.Dir, err)
		}
		switch {
		case m.Access == ecosystem.Shared && m.Overlay:
			cp := p.t.TempDir()
			if err := copyTree(dir, cp); err != nil {
				return ecosystemtest.Outcome{}, fmt.Errorf("copying the overlay cache %s: %w", m.Name, err)
			}
			if cp, err = filepath.EvalSymlinks(cp); err != nil {
				return ecosystemtest.Outcome{}, err
			}
			cfg.Mounts = append(cfg.Mounts, Mount{Source: cp, Target: m.Place, Role: workspace.RoleCache})
		case m.Access == ecosystem.Shared:
			cfg.Mounts = append(cfg.Mounts, Mount{Source: dir, Target: m.Place, ReadOnly: true, Role: workspace.RoleCache})
			watched[m.Name] = dir
		default:
			cfg.Mounts = append(cfg.Mounts, Mount{Source: dir, Target: m.Place, Role: workspace.RoleCache})
		}
	}
	before, err := snapshots(watched)
	if err != nil {
		return ecosystemtest.Outcome{}, err
	}
	stdout, stderr, exit, err := Run(ctx, cfg, c.Argv, nil, WithLockDir(p.lockDir))
	if err != nil {
		return ecosystemtest.Outcome{}, err
	}
	after, err := snapshots(watched)
	if err != nil {
		return ecosystemtest.Outcome{}, err
	}
	var wrote []string
	for name := range watched {
		if !maps.Equal(before[name], after[name]) {
			wrote = append(wrote, name)
		}
	}
	slices.Sort(wrote)
	return ecosystemtest.Outcome{
		Exit:    exit,
		Output:  string(stdout) + string(stderr),
		Network: false,
		Wrote:   wrote,
	}, nil
}

// snapshots is each watched cache's host tree, by name, as snapshot gives it.
func snapshots(watched map[string]string) (map[string]map[string]string, error) {
	out := make(map[string]map[string]string, len(watched))
	for name, dir := range watched {
		s, err := snapshot(dir)
		if err != nil {
			return nil, fmt.Errorf("the cache %s: %w", name, err)
		}
		out[name] = s
	}
	return out, nil
}

// snapshot is the tree at dir: each path, relative, with its size, modification
// time and mode.
func snapshot(dir string) (map[string]string, error) {
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out[rel] = fmt.Sprintf("%d %d %v", fi.Size(), fi.ModTime().UnixNano(), fi.Mode())
		return nil
	})
	return out, err
}

// copyTree copies the tree at src into dst, which is made when missing: its
// directories, its regular files and its links, as links. Anything else is
// skipped, as the table's own copies skip it.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch mode := fi.Mode(); {
		case mode.IsDir():
			return os.MkdirAll(target, 0o755)
		case mode&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case mode.IsRegular():
			return copyFile(p, target, mode.Perm()|0o600)
		}
		return nil
	})
}

// copyFile copies the regular file src to a new file dst with perm.
func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// mergeEnv is the lists' NAME=value entries, each name once: a name given again
// later takes the later value, and keeps the place of its first entry.
func mergeEnv(lists ...[]string) []string {
	var out []string
	at := map[string]int{}
	for _, l := range lists {
		for _, kv := range l {
			name, _, _ := strings.Cut(kv, "=")
			if i, ok := at[name]; ok {
				out[i] = kv
				continue
			}
			at[name] = len(out)
			out = append(out, kv)
		}
	}
	return out
}
