//go:build docker

package checkout

// Real-docker tests for a place's ecosystem caches: a Go fetch that brings a module
// into the place's shared module cache, a second fetch over the same cache, a sweep
// that reruns after the host cache is gone, the removal of a place's cache volumes
// and directories at an end, and a cargo home the place can write. They run as the
// other real-docker tests do: AGENTWORKSPACE_CHECKOUT_IMAGE names the image (one with
// go, and cargo for the cargo test) and AGENTWORKSPACE_CHECKOUT_RUNTIME the runtime.

import (
	"context"
	goversion "go/version"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// goModule is the module the Go fetch brings into the place: small, with no
// requirement of its own.
const goModule = "github.com/pkg/errors@v0.9.1"

// hostCacheDir is an empty host directory for a cache, made under the package
// directory: a place path under /tmp is refused, so t.TempDir is not used. It is
// resolved, and removed when the test ends.
func hostCacheDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", "cache-")
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeCacheDir(t, r) })
	return r
}

// removeCacheDir removes dir. Go makes the module cache's files and directories
// read-only, so each entry is made writable first. A missing dir is not an error.
func removeCacheDir(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if err := os.Chmod(p, 0o700); err != nil {
			t.Errorf("make %s writable: %v", p, err)
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		t.Errorf("remove %s: %v", dir, err)
	}
}

// shippedNamed is the shipped ecosystem named name, as the maker's config holds it.
func shippedNamed(t *testing.T, name string) ecosystem.Ecosystem {
	t.Helper()
	shipped, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	cfg, ok := shipped[name]
	if !ok {
		t.Fatalf("no shipped ecosystem %q", name)
	}
	e, err := ecosystem.FromConfig(name, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// goCachePlace is a real place over a small Go module. Its mod cache is the host
// directory mod, which the place overlays (the host copy is never written), and its
// build cache is the host directory build, a per-place cache. The module names no
// requirement, and its main package imports github.com/pkg/errors, which the place
// has no copy of until a fetch brings it.
func goCachePlace(t *testing.T, mod, build string) *realPlace {
	t.Helper()
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Ecosystems = []ecosystem.Ecosystem{goEcosystem(t, nil)}
		o.FetchProxy = &container.ProxySidecar{Binary: egressProxy(t)}
		o.ResolveCache = resolveTo(map[string]string{"mod": mod, "build": build})
	})
	commit(t, p.g, p.repo, "go.mod", "module example.test/app\n\ngo 1.22\n")
	commit(t, p.g, p.repo, "main.go", "package main\n\nimport \"github.com/pkg/errors\"\n\nfunc main() {\n\tprintln(errors.New(\"built\").Error())\n}\n")
	return p
}

// goBuild runs go build ./... in the place's repository, with no environment of the
// test's own: the place's environment must carry the Go settings. It fails the test
// unless the build exits 0.
func (p *realPlace) goBuild() {
	p.t.Helper()
	o, e, code, err := p.c.Exec(p.ctx, []string{"go", "build", "./..."}, nil, p.evalRepo, nil)
	if err != nil || code != 0 {
		p.t.Fatalf("go build ./...: exit %d, error %v, output %q, stderr %q", code, err, o, e)
	}
}

// TestDockerGoRunsTheVersionTheProjectNames builds a module whose go line names a
// newer Go than the image's in a place without a network, over this machine's own
// module cache. It is skipped when that cache holds no such toolchain.
func TestDockerGoRunsTheVersionTheProjectNames(t *testing.T) {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	mod := strings.TrimSpace(string(out))
	p := goCachePlace(t, mod, hostCacheDir(t))
	out, err = exec.CommandContext(p.ctx, "docker", "run", "--rm", "--network", "none", "-e", "GOTOOLCHAIN=local", p.image, "go", "env", "GOVERSION").Output()
	if err != nil {
		t.Fatal(err)
	}
	want, suffix := "", "."+runtime.GOOS+"-"+runtime.GOARCH+".ziphash"
	held, _ := filepath.Glob(filepath.Join(mod, "cache/download/golang.org/toolchain/@v/v0.0.1-go*"+suffix))
	for _, h := range held {
		v := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(h), "v0.0.1-"), suffix)
		if goversion.Compare(v, strings.TrimSpace(string(out))) > 0 {
			want = v
		}
	}
	if want == "" {
		t.Skipf("%s holds no go newer than the image's %s", mod, out)
	}
	commit(t, p.g, p.repo, "go.mod", "module example.test/app\n\ngo "+strings.TrimPrefix(want, "go")+"\n")
	commit(t, p.g, p.repo, "main.go", "package main\n\nfunc main() {}\n")
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})
	p.goBuild()
	if o, e, code, err := p.c.Exec(p.ctx, []string{"go", "env", "GOVERSION"}, nil, p.evalRepo, nil); err != nil || code != 0 || strings.TrimSpace(string(o)) != want {
		t.Errorf("go in the place is %q (exit %d, %v, %s), want %s", o, code, err, e, want)
	}
}

// dockerVolumes is the names of the volumes docker holds.
func dockerVolumes(t *testing.T, ctx context.Context) []string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q").CombinedOutput()
	if err != nil {
		t.Fatalf("docker volume ls: %v: %s", err, out)
	}
	return strings.Fields(string(out))
}

// TestDockerFetchBringsAGoModuleIntoThePlace: a Go fetch that adds a module the
// host's empty module cache lacks brings it into the place's overlay of the cache,
// with no failure and the mod cache's entries brought. The place's own build, with no
// Go variable set by the test, then succeeds offline, and the host cache is still
// empty.
func TestDockerFetchBringsAGoModuleIntoThePlace(t *testing.T) {
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})

	res, err := p.m.Fetch(p.ctx, p.id, agentworkspace.FetchRequest{Ecosystem: "go", Add: []string{goModule}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("Fetch = %+v, want the fetch to run and nothing to fail", res)
	}
	if c := fetchedCache(t, res.Caches, "mod"); c.Err != "" || c.Brought == 0 {
		t.Errorf("mod cache = %+v, want its entries brought with no error", c)
	}
	p.goBuild()
	if left, err := os.ReadDir(mod); err != nil || len(left) != 0 {
		t.Errorf("the host module cache was written: %v (err %v)", left, err)
	}
}

// TestDockerFetchTwiceKeepsTheCache: a second fetch of the same request, over the
// cache the first one brought, succeeds, and the place's build still works.
func TestDockerFetchTwiceKeepsTheCache(t *testing.T) {
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})

	req := agentworkspace.FetchRequest{Ecosystem: "go", Add: []string{goModule}}
	for i := range 2 {
		res, err := p.m.Fetch(p.ctx, p.id, req)
		if err != nil {
			t.Fatalf("fetch %d: %v", i+1, err)
		}
		if res.Failed != "" {
			t.Fatalf("fetch %d = %+v, want nothing to fail", i+1, res)
		}
	}
	p.goBuild()
}

// TestDockerSweepRerunsWithTheHostCacheGone makes a Go place, commits inside it,
// removes the host module cache, removes the place's container behind the maker's
// back and crashes the maker. A sweep reruns the pack, which mounts no cache, so the
// commit lands on the branch and the container is gone.
func TestDockerSweepRerunsWithTheHostCacheGone(t *testing.T) {
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})
	p.commitAgentWork()
	removeCacheDir(t, mod)
	if out, err := exec.CommandContext(p.ctx, "docker", "rm", "-f", p.name).CombinedOutput(); err != nil {
		t.Fatalf("docker rm -f %s: %v: %s", p.name, err, out)
	}
	p.crash()

	swept, err := p.reopen().Sweep(p.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if s := sweptPlace(t, swept, p.id); s.Action != "returned" || s.Err != "" {
		t.Errorf("the sweep of the place whose container and host cache are gone = %+v, want returned with no error", s)
	}
	if got := p.landedCommits(); got != "1" {
		t.Errorf("commits of the branch past main = %s, want the agent's commit", got)
	}
	if left := p.containersLeft(); left != "" {
		t.Errorf("docker ps left %q behind", left)
	}
}

// TestDockerReturnRemovesTheCacheVolumes makes a Go place, builds in it so the
// build cache holds files, and ends it: once by Return and once by Abandon. Each
// end leaves none of the volumes the manifest records for the place's caches, and
// none of their directories, so nothing the place's container wrote blocks the
// removal.
func TestDockerReturnRemovesTheCacheVolumes(t *testing.T) {
	for _, end := range []string{"return", "abandon"} {
		t.Run(end, func(t *testing.T) {
			mod, build := hostCacheDir(t), hostCacheDir(t)
			p := goCachePlace(t, mod, build)
			p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})
			if res, err := p.m.Fetch(p.ctx, p.id, agentworkspace.FetchRequest{Ecosystem: "go", Add: []string{goModule}}); err != nil || res.Failed != "" {
				t.Fatalf("Fetch = %+v, error %v, want the module brought", res, err)
			}
			p.goBuild()

			mf, err := ReadManifest(filepath.Join(p.state, p.id))
			if err != nil {
				t.Fatal(err)
			}
			var volumes, dirs []string
			for _, c := range mf.Caches {
				if c.Volume != "" {
					volumes = append(volumes, c.Volume)
				}
				if c.Dir != "" {
					dirs = append(dirs, c.Dir)
				}
			}
			if len(volumes) == 0 || len(dirs) == 0 {
				t.Fatalf("the place records volumes %v and directories %v, want both", volumes, dirs)
			}

			if end == "return" {
				_, err = p.m.Return(p.ctx, p.id)
			} else {
				_, err = p.m.Abandon(p.ctx, p.id)
			}
			if err != nil {
				t.Fatalf("%s: %v", end, err)
			}
			live := dockerVolumes(t, p.ctx)
			for _, v := range volumes {
				if slices.Contains(live, v) {
					t.Errorf("after %s the volume %s is still there", end, v)
				}
			}
			for _, d := range dirs {
				if _, err := os.Stat(d); !os.IsNotExist(err) {
					t.Errorf("after %s the cache directory %s is kept: %v", end, d, err)
				}
			}
		})
	}
}

// TestDockerCargoHomeIsWritable makes a cargo place. In the place, the place user can
// write under CARGO_HOME, and the registry cache is mounted at its path under it. The
// test is skipped when the image has no cargo.
func TestDockerCargoHomeIsWritable(t *testing.T) {
	image, runtime := realImage(t)
	if out, err := exec.Command("docker", "run", "--rm", "--runtime", string(runtime), image, "sh", "-c", "command -v cargo").CombinedOutput(); err != nil {
		t.Skipf("the image %s has no cargo: %v: %s", image, err, out)
	}
	reg, git := hostCacheDir(t), hostCacheDir(t)
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Ecosystems = []ecosystem.Ecosystem{shippedNamed(t, "cargo")}
		o.FetchProxy = &container.ProxySidecar{Binary: egressProxy(t)}
		o.ResolveCache = resolveTo(map[string]string{"registry": reg, "git": git})
	})
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"cargo"}})

	o, e, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", `touch "$CARGO_HOME/x" && grep -qF " $CARGO_HOME/registry " /proc/mounts && echo writable`}, nil, "", nil)
	if err != nil || code != 0 || !strings.Contains(string(o), "writable") {
		t.Errorf("the cargo home is not writable with the registry mounted under it: exit %d, error %v, output %q, stderr %q", code, err, o, e)
	}
}
