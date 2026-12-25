//go:build docker

package checkout

// Real-docker tests for a pnpm place's caches: an offline install that resolves a
// version from the shared metadata cache, and a fetch whose metadata replaces what
// the place had. AGENTWORKSPACE_CHECKOUT_IMAGE names an image with pnpm 10, else
// they are skipped. The first warms its own host caches from the npm registry, and
// the second fetches from it; neither touches this machine's pnpm store or cache.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

const (
	pnpmWorkspaceYAML = "packages:\n  - packages/*\n"
	pnpmRootJSON      = "{\"name\":\"root\",\"private\":true}\n"
	// pnpmMetadataFile is pnpm 10's mirror of is-number's metadata under its
	// cache directory.
	pnpmMetadataFile = "metadata-v1.3/registry.npmjs.org/is-number.json"
)

// pnpmMember is the package.json of a workspace member name that depends on
// is-number at spec.
func pnpmMember(name, spec string) string {
	return fmt.Sprintf("{\"name\":%q,\"version\":\"1.0.0\",\"dependencies\":{\"is-number\":%q}}\n", name, spec)
}

// needPnpm skips the test when the image has no pnpm.
func needPnpm(t *testing.T) {
	t.Helper()
	image, runtime := realImage(t)
	if out, err := exec.Command("docker", "run", "--rm", "--runtime", string(runtime), "--entrypoint", "sh", image, "-c", "command -v pnpm").CombinedOutput(); err != nil {
		t.Skipf("the image %s has no pnpm: %v: %s", image, err, out)
	}
}

// pnpmPlace is a real place over a pnpm workspace of files, with its store and
// metadata caches in the host directories store and metadata.
func pnpmPlace(t *testing.T, store, metadata string, files map[string]string) *realPlace {
	t.Helper()
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Ecosystems = []ecosystem.Ecosystem{shippedNamed(t, "pnpm")}
		o.FetchProxy = &container.ProxySidecar{Binary: egressProxy(t)}
		o.ResolveCache = resolveTo(map[string]string{"store": store, "metadata": metadata})
	})
	for name, content := range files {
		commit(t, p.g, p.repo, name, content)
	}
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"pnpm"}})
	return p
}

// sh runs script in the place's repository, with the place's environment and env,
// and returns its output and exit status.
func (p *realPlace) sh(script string, env ...string) (string, int) {
	p.t.Helper()
	o, e, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", script}, env, p.evalRepo, nil)
	if err != nil {
		p.t.Fatalf("exec %q: %v", script, err)
	}
	return string(o) + string(e), code
}

// addMember adds the workspace member packages/b, depending on is-number at a
// range no manifest names.
func (p *realPlace) addMember() {
	p.t.Helper()
	if out, code := p.sh("mkdir -p packages/b && printf '%s' '" + pnpmMember("b", ">=6.0.0 <7") + "' > packages/b/package.json"); code != 0 {
		p.t.Fatalf("add packages/b: exit %d: %s", code, out)
	}
}

// installsOffline runs pnpm install --offline, which must add packages/b to the
// lockfile and link is-number for it.
func (p *realPlace) installsOffline() {
	p.t.Helper()
	if out, code := p.sh("pnpm install --offline"); code != 0 {
		p.t.Fatalf("pnpm install --offline: exit %d: %s", code, out)
	}
	if out, code := p.sh("grep -q '^  packages/b:' pnpm-lock.yaml && test -f packages/b/node_modules/is-number/package.json"); code != 0 {
		p.t.Errorf("the lockfile has no packages/b, or its dependency is not there: exit %d: %s", code, out)
	}
}

// TestDockerPnpmOfflineInstallResolves: in a place, a new workspace member that
// depends on a package already in the store is installed offline, its version
// resolved from the shared metadata cache. With an empty cache directory the same
// install fails, and the host's metadata is not written.
func TestDockerPnpmOfflineInstallResolves(t *testing.T) {
	needPnpm(t)
	image, runtime := realImage(t)
	store, metadata, warm := hostCacheDir(t), hostCacheDir(t), hostCacheDir(t)
	files := map[string]string{
		"pnpm-workspace.yaml":     pnpmWorkspaceYAML,
		"package.json":            pnpmRootJSON,
		"packages/a/package.json": pnpmMember("a", "^6.0.0"),
		".gitignore":              "node_modules\n",
	}
	// The host's caches and the lockfile, as an install on the host leaves them.
	for name, content := range files {
		writeFile(t, filepath.Join(warm, name), content)
	}
	out, err := exec.Command("docker", "run", "--rm", "--runtime", string(runtime),
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-e", "HOME=/tmp", "-e", "npm_config_store_dir=/c/store", "-e", "npm_config_cache_dir=/c/metadata",
		"-v", store+":/c/store", "-v", metadata+":/c/metadata", "-v", warm+":/w", "-w", "/w",
		"--entrypoint", "pnpm", image, "install").CombinedOutput()
	if err != nil {
		t.Fatalf("warming the host caches: %v: %s", err, out)
	}
	lock, err := os.ReadFile(filepath.Join(warm, "pnpm-lock.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	files["pnpm-lock.yaml"] = string(lock)
	before, err := os.ReadFile(filepath.Join(metadata, pnpmMetadataFile))
	if err != nil {
		t.Fatal(err)
	}

	p := pnpmPlace(t, store, metadata, files)
	p.addMember()
	if out, code := p.sh("pnpm install --offline", "npm_config_cache_dir=/tmp/no-metadata"); code == 0 || !strings.Contains(out, "ERR_PNPM_NO_OFFLINE_META") {
		t.Errorf("with no metadata: exit %d: %s; want ERR_PNPM_NO_OFFLINE_META", code, out)
	}
	p.installsOffline()
	if after, err := os.ReadFile(filepath.Join(metadata, pnpmMetadataFile)); err != nil || string(after) != string(before) {
		t.Errorf("the host's metadata was changed (%v)", err)
	}
}

// TestDockerPnpmFetchBringsItsMetadata: a fetch of a new package brings the
// metadata it resolved into the place, over the older copy the host's cache holds,
// so an offline install then resolves it by a range.
func TestDockerPnpmFetchBringsItsMetadata(t *testing.T) {
	needPnpm(t)
	store, metadata := hostCacheDir(t), hostCacheDir(t)
	// A copy from before the package had any version.
	stale := "{\"name\":\"is-number\",\"dist-tags\":{},\"versions\":{}}\n"
	writeFile(t, filepath.Join(metadata, pnpmMetadataFile), stale)
	p := pnpmPlace(t, store, metadata, map[string]string{
		"pnpm-workspace.yaml":     pnpmWorkspaceYAML,
		"package.json":            pnpmRootJSON,
		"packages/a/package.json": "{\"name\":\"a\",\"version\":\"1.0.0\"}\n",
		".gitignore":              "node_modules\n",
	})

	res, err := p.m.Fetch(p.ctx, p.id, agentworkspace.FetchRequest{Ecosystem: "pnpm", Dir: "packages/a", Add: []string{"is-number@^6.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("Fetch = %+v, want the fetch to run and nothing to fail", res)
	}
	for _, name := range []string{"store", "metadata"} {
		if c := fetchedCache(t, res.Caches, name); c.Err != "" || c.Brought == 0 {
			t.Errorf("%s cache = %+v, want its entries brought with no error", name, c)
		}
	}
	p.addMember()
	p.installsOffline()
	if got, err := os.ReadFile(filepath.Join(metadata, pnpmMetadataFile)); err != nil || string(got) != stale {
		t.Errorf("the host's metadata was changed (%v): %s", err, got)
	}
}
