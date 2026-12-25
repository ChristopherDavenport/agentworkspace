package checkout

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// testEcosystem is the tests' stand-in for a language: the fields a test reads or
// changes, and nothing checked. The maker never calls Recognise, Toolchain or
// Context, so they give nothing. The entries below hold only what these tests
// read, some values shortened; the shipped entries are those of
// github.com/ChristopherDavenport/agentecosystem.
type testEcosystem struct {
	name       string
	caches     []ecosystem.Cache
	offline    map[string]string
	afterFetch [][]string
	dirs       ecosystem.Dirs
	// fetch is the request Dependencies gives. Its Commands run on every fetch,
	// after add with the packages, or resolve when there are none.
	fetch        fetch.Request
	add, resolve []string
}

func (e *testEcosystem) Name() string                   { return e.name }
func (e *testEcosystem) Recognise(*os.Root) bool        { return false }
func (e *testEcosystem) Toolchain() ecosystem.Toolchain { return ecosystem.Toolchain{} }
func (e *testEcosystem) Caches() []ecosystem.Cache      { return slices.Clone(e.caches) }
func (e *testEcosystem) Offline() map[string]string     { return maps.Clone(e.offline) }
func (e *testEcosystem) AfterFetch() [][]string         { return slices.Clone(e.afterFetch) }
func (e *testEcosystem) Context() []string              { return nil }

func (e *testEcosystem) Dirs() ecosystem.Dirs {
	return ecosystem.Dirs{Never: slices.Clone(e.dirs.Never), OnlyTracked: slices.Clone(e.dirs.OnlyTracked)}
}

func (e *testEcosystem) Dependencies(dir string, add []string) (fetch.Request, error) {
	req := e.fetch
	first := e.resolve
	if len(add) > 0 && e.add != nil {
		first = append(slices.Clone(e.add), add...)
	}
	req.Commands = nil
	if first != nil {
		req.Commands = append(req.Commands, first)
	}
	req.Commands = append(req.Commands, e.fetch.Commands...)
	req.Env = maps.Clone(req.Env)
	req.Hosts = slices.Clone(req.Hosts)
	req.Dir = dir
	for _, c := range e.caches {
		req.Caches = append(req.Caches, c.Name)
	}
	return req, nil
}

// standIn is the stand-in named name.
func standIn(t *testing.T, name string) ecosystem.Ecosystem {
	t.Helper()
	switch name {
	case "go":
		return goEcosystem(nil)
	case "npm":
		return npmEcosystem()
	case "pnpm":
		return pnpmEcosystem()
	case "cargo":
		return cargoEcosystem()
	case "uv":
		return uvEcosystem()
	}
	t.Fatalf("no stand-in ecosystem %q", name)
	return nil
}

// commandDir is a cache directory given by a command. No test runs it: each gives
// the maker its own resolver.
func commandDir(argv ...string) ecosystem.CacheDir { return ecosystem.CacheDir{Command: argv} }

// goEcosystem is the go stand-in, changed by change when it is not nil.
func goEcosystem(change func(*testEcosystem)) *testEcosystem {
	e := &testEcosystem{
		name: "go",
		dirs: ecosystem.Dirs{OnlyTracked: []string{"vendor"}},
		caches: []ecosystem.Cache{
			{Name: "mod", Dir: commandDir("go", "env", "GOMODCACHE"), Env: "GOMODCACHE", Access: ecosystem.Shared, Overlay: true, ReadRoot: true},
			{Name: "build", Dir: commandDir("go", "env", "GOCACHE"), Env: "GOCACHE", Access: ecosystem.PerPlace},
		},
		offline: map[string]string{"GOPROXY": "off", "GONOSUMDB": "*", "GOTOOLCHAIN": "auto", "GOPATH": "{home}/go"},
		add:     []string{"go", "get", "--"},
		fetch: fetch.Request{
			Commands: [][]string{{"go", "mod", "download", "all"}},
			Hosts:    []string{"proxy.golang.org", "sum.golang.org"},
			Start:    []string{"go.mod", "go.sum", "go.work", "go.work.sum", "**/go.mod", "**/go.sum"},
			Env: map[string]string{
				"GOMODCACHE": "{staging}/mod", "GOPATH": "{staging}/gopath", "GOFLAGS": "-modcacherw",
				"GOPROXY": "https://proxy.golang.org", "GOSUMDB": "sum.golang.org", "GOTOOLCHAIN": "local",
				"GOCACHE": "/tmp/gocache",
			},
			Back: fetch.Back{Whole: []string{"**/go.mod", "**/go.sum", "go.work.sum"}},
		},
	}
	if change != nil {
		change(e)
	}
	return e
}

func npmEcosystem() *testEcosystem {
	return &testEcosystem{
		name: "npm",
		dirs: ecosystem.Dirs{Never: []string{"node_modules"}},
		caches: []ecosystem.Cache{
			{Name: "cache", Dir: commandDir("npm", "config", "get", "cache"), Env: "npm_config_cache", Access: ecosystem.Shared, Overlay: true, Replace: []string{"_cacache/index-v5/**"}},
		},
		offline:    map[string]string{"npm_config_offline": "true", "npm_config_update_notifier": "false", "COREPACK_ENABLE_NETWORK": "0"},
		afterFetch: [][]string{{"npm", "install", "--offline", "--ignore-scripts"}},
		resolve:    []string{"npm", "install", "--package-lock-only", "--ignore-scripts", "--"},
		fetch: fetch.Request{
			Commands: [][]string{{"npm", "ci", "--ignore-scripts"}},
			Hosts:    []string{"registry.npmjs.org"},
			Start:    []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "**/package.json"},
			Env:      map[string]string{"npm_config_cache": "{staging}/cache", "npm_config_ignore_scripts": "true"},
			Back: fetch.Back{
				Whole:      []string{"package-lock.json", "npm-shrinkwrap.json"},
				JSONFields: map[string][]string{"**/package.json": {"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"}},
			},
		},
	}
}

func pnpmEcosystem() *testEcosystem {
	// held are the flags every pnpm command of a fetch and after it carries.
	held := []string{"--ignore-scripts", "--ignore-pnpmfile", "--config.manage-package-manager-versions=false", "--config.pm-on-fail=ignore"}
	pnpm := func(sub ...string) []string { return append(append([]string{"pnpm"}, sub...), held...) }
	return &testEcosystem{
		name: "pnpm",
		dirs: ecosystem.Dirs{Never: []string{"node_modules"}},
		caches: []ecosystem.Cache{
			{Name: "store", Dir: commandDir("pnpm", "store", "path"), Env: "npm_config_store_dir", Access: ecosystem.Shared, Overlay: true},
			{Name: "metadata", Dir: commandDir("pnpm", "config", "get", "cache-dir"), Env: "npm_config_cache_dir", Access: ecosystem.Shared, Overlay: true,
				Replace: []string{"metadata*/**", "v*/metadata*/**"}},
		},
		offline:    map[string]string{"npm_config_offline": "true", "pnpm_config_offline": "true", "COREPACK_ENABLE_NETWORK": "0"},
		afterFetch: [][]string{pnpm("install", "--offline")},
		add:        append(pnpm("add"), "--"),
		resolve:    pnpm("install", "--lockfile-only"),
		fetch: fetch.Request{
			Commands: [][]string{pnpm("fetch")},
			Hosts:    []string{"registry.npmjs.org"},
			Start:    []string{"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "**/package.json"},
			Env: map[string]string{
				"npm_config_store_dir": "{staging}/store", "npm_config_cache_dir": "{staging}/metadata",
				"npm_config_ignore_scripts": "true", "npm_config_update_notifier": "false",
				"pnpm_config_store_dir": "{staging}/store", "pnpm_config_cache_dir": "{staging}/metadata",
				"pnpm_config_ignore_scripts": "true", "pnpm_config_update_notifier": "false",
				"COREPACK_ENABLE_PROJECT_SPEC": "0",
			},
			Back: fetch.Back{
				Whole:      []string{"pnpm-lock.yaml"},
				JSONFields: map[string][]string{"**/package.json": {"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"}},
			},
		},
	}
}

func cargoEcosystem() *testEcosystem {
	return &testEcosystem{
		name: "cargo",
		caches: []ecosystem.Cache{
			{Name: "registry", Dir: commandDir("cargo-registry-dir"), Env: "CARGO_HOME", Under: "registry", Access: ecosystem.Shared, Overlay: true, Replace: []string{"index/**"}, ReadRoot: true},
			{Name: "git", Dir: commandDir("cargo-git-dir"), Env: "CARGO_HOME", Under: "git", Access: ecosystem.Shared, Overlay: true},
		},
		offline:    map[string]string{"CARGO_HOME": "{home}/.cargo", "CARGO_NET_OFFLINE": "true"},
		afterFetch: [][]string{{"cargo", "fetch", "--offline"}},
		fetch: fetch.Request{
			Commands: [][]string{{"cargo", "fetch"}},
			Hosts:    []string{"index.crates.io", "static.crates.io"},
			Start:    []string{"Cargo.toml", "Cargo.lock", "**/Cargo.toml"},
			Stubs:    []string{"**/*.rs"},
			Env:      map[string]string{"CARGO_HOME": "{staging}"},
			Back:     fetch.Back{Whole: []string{"**/Cargo.lock", "**/Cargo.toml"}},
		},
	}
}

// uvEcosystem has a shared overlay cache and a shared cache with no overlay, which
// a place mounts read-only.
func uvEcosystem() *testEcosystem {
	return &testEcosystem{
		name: "uv",
		caches: []ecosystem.Cache{
			{Name: "cache", Dir: commandDir("uv", "cache", "dir"), Env: "UV_CACHE_DIR", Access: ecosystem.Shared, Overlay: true, Replace: []string{"simple-v*/**"}},
			{Name: "python", Dir: commandDir("uv", "python", "dir"), Env: "UV_PYTHON_INSTALL_DIR", Access: ecosystem.Shared},
		},
		offline:    map[string]string{"UV_OFFLINE": "1", "UV_PYTHON_DOWNLOADS": "never", "UV_LINK_MODE": "copy"},
		afterFetch: [][]string{{"uv", "sync", "--frozen", "--no-install-workspace"}},
		resolve:    []string{"uv", "lock", "--no-build"},
		fetch: fetch.Request{
			Commands: [][]string{{"uv", "sync", "--frozen", "--no-build", "--no-install-workspace", "--all-packages", "--all-extras", "--all-groups"}},
			Hosts:    []string{"pypi.org", "files.pythonhosted.org"},
			Start:    []string{"pyproject.toml", "uv.lock", ".python-version", "**/pyproject.toml", "**/.python-version"},
			Env:      map[string]string{"UV_CACHE_DIR": "{staging}/cache", "UV_NO_BUILD": "1"},
			Back:     fetch.Back{Whole: []string{"**/pyproject.toml", "uv.lock"}},
		},
	}
}
