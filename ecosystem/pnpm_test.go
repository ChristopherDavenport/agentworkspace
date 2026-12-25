package ecosystem_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// pnpmCache is the shipped pnpm entry's cache named name.
func pnpmCache(t *testing.T, name string) ecosystem.Cache {
	t.Helper()
	for _, c := range shipped(t)["pnpm"].Caches() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the pnpm entry has no cache %q", name)
	return ecosystem.Cache{}
}

// TestShippedPnpmMetadataCache holds pnpm's metadata cache to what an offline
// resolution needs: shared and an overlay as the store is, named by the variable
// pnpm reads, with its metadata files replaced by a fetch's, and a fetch that
// writes its own into the staging directory the cache is taken from.
func TestShippedPnpmMetadataCache(t *testing.T) {
	c := pnpmCache(t, "metadata")
	if c.Access != ecosystem.Shared || !c.Overlay || c.ReadRoot || c.Under != "" || c.Env != "npm_config_cache_dir" {
		t.Errorf("metadata cache = %+v, want shared, an overlay, npm_config_cache_dir", c)
	}
	if want := []string{"metadata*/**", "v*/metadata*/**"}; !slices.Equal(c.Replace, want) {
		t.Errorf("replace = %v, want %v", c.Replace, want)
	}
	req, err := shipped(t)["pnpm"].Dependencies(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Env["npm_config_cache_dir"]; got != "{staging}/metadata" {
		t.Errorf("fetch env npm_config_cache_dir = %q, want {staging}/metadata", got)
	}
	if !slices.Contains(req.Caches, "metadata") {
		t.Errorf("fetch caches = %v, want metadata among them", req.Caches)
	}
}

// TestShippedPnpmMetadataDir runs the metadata cache's command as the resolver
// does, over a pnpm that answers config get as pnpm does: undefined when nothing
// sets cache-dir, and a set value as written, ~ included.
func TestShippedPnpmMetadataDir(t *testing.T) {
	skipWithoutShell(t)
	home := t.TempDir()
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		// pnpm is the body of the pnpm script; "" leaves pnpm off the PATH.
		pnpm    string
		uname   string
		environ []string
		want    string // "" wants ErrCacheCommand
	}{
		{name: "nothing set, Linux", pnpm: "echo undefined", uname: "Linux", want: home + "/.cache/pnpm"},
		{name: "nothing set, macOS", pnpm: "echo undefined", uname: "Darwin", want: home + "/Library/Caches/pnpm"},
		{name: "nothing set, no output", pnpm: ":", uname: "Linux", want: home + "/.cache/pnpm"},
		{name: "XDG_CACHE_HOME, Linux", pnpm: "echo undefined", uname: "Linux", environ: []string{"XDG_CACHE_HOME=" + home + "/x"}, want: home + "/x/pnpm"},
		{name: "XDG_CACHE_HOME, macOS", pnpm: "echo undefined", uname: "Darwin", environ: []string{"XDG_CACHE_HOME=" + home + "/x"}, want: home + "/x/pnpm"},
		{name: "set", pnpm: "echo /srv/pnpm-cache", uname: "Linux", want: "/srv/pnpm-cache"},
		{name: "set under ~", pnpm: "echo '~/my cache'", uname: "Linux", want: home + "/my cache"},
		{name: "set by the variable", pnpm: `echo "$npm_config_cache_dir"`, uname: "Linux", environ: []string{"npm_config_cache_dir=" + home + "/v"}, want: home + "/v"},
		{name: "a warning on stderr", pnpm: "echo ' WARN  Failed to replace env' >&2; echo /srv/c", uname: "Linux", want: "/srv/c"},
		{name: "set to a relative path", pnpm: "echo cache", uname: "Linux"},
		{name: "pnpm fails", pnpm: "exit 1", uname: "Linux"},
		{name: "no pnpm", uname: "Linux"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			script(t, bin, "uname", "echo "+tt.uname)
			// sh alone of the host's, so the host's own pnpm is not on the PATH.
			sh, err := filepath.EvalSymlinks("/bin/sh")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
				t.Fatal(err)
			}
			if tt.pnpm != "" {
				script(t, bin, "pnpm", tt.pnpm)
			}
			loc, err := ecosystem.ResolveCacheDir(context.Background(), pnpmCache(t, "metadata"), ecosystem.ResolveOptions{
				Home: home, Path: bin, Environ: tt.environ,
			})
			if tt.want == "" {
				if !errors.Is(err, ecosystem.ErrCacheCommand) {
					t.Fatalf("got %+v, %v; want ErrCacheCommand", loc, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if loc.Path != tt.want {
				t.Errorf("got %q, want %q", loc.Path, tt.want)
			}
		})
	}
}

// TestShippedPnpmSettingsHaveBothNames holds every setting the pnpm entry gives
// through an environment variable to both names: pnpm 10 and earlier read
// npm_config_*, pnpm 11 and later only pnpm_config_*.
func TestShippedPnpmSettingsHaveBothNames(t *testing.T) {
	e := shipped(t)["pnpm"]
	req, err := e.Dependencies(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	for what, env := range map[string]map[string]string{"offline": e.Offline(), "fetch": req.Env} {
		found := 0
		for k, v := range env {
			name, ok := strings.CutPrefix(k, "npm_config_")
			if !ok {
				continue
			}
			found++
			if got, ok := env["pnpm_config_"+name]; !ok || got != v {
				t.Errorf("%s env: %s=%q, but pnpm_config_%s = %q (set %v)", what, k, v, name, got, ok)
			}
		}
		if found == 0 {
			t.Errorf("%s env holds no npm_config_ variable: %v", what, env)
		}
	}
}

// TestShippedPnpmCommandsHoldTheProjectOff holds every command of a pnpm fetch,
// and every one after it, to the flags that keep the project's files from having
// pnpm run its code: no scripts, no pnpmfile, and no other pnpm than the image's,
// whichever packageManager names (manage-package-manager-versions is pnpm 10's
// setting, pm-on-fail pnpm 11's). Variables are not enough: the project's
// pnpm-workspace.yaml, which the fetch is given, overrides them.
func TestShippedPnpmCommandsHoldTheProjectOff(t *testing.T) {
	flags := []string{
		"--ignore-scripts", "--ignore-pnpmfile",
		"--config.manage-package-manager-versions=false", "--config.pm-on-fail=ignore",
	}
	e := shipped(t)["pnpm"]
	cmds := e.AfterFetch()
	for _, add := range [][]string{nil, {"left-pad"}} {
		req, err := e.Dependencies(".", add)
		if err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, req.Commands...)
	}
	for _, cmd := range cmds {
		// A flag after -- is a package's name.
		if i := slices.Index(cmd, "--"); i >= 0 {
			cmd = cmd[:i]
		}
		for _, f := range flags {
			if !slices.Contains(cmd, f) {
				t.Errorf("%v has no %s", cmd, f)
			}
		}
	}
}

// TestShippedFetchesKeepCorepackFromTheProject holds the npm and pnpm fetches to
// not reading the project's packageManager through a corepack shim.
func TestShippedFetchesKeepCorepackFromTheProject(t *testing.T) {
	for _, name := range []string{"npm", "pnpm"} {
		req, err := shipped(t)[name].Dependencies(".", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Env["COREPACK_ENABLE_PROJECT_SPEC"]; got != "0" {
			t.Errorf("%s fetch env COREPACK_ENABLE_PROJECT_SPEC = %q, want 0", name, got)
		}
	}
}
