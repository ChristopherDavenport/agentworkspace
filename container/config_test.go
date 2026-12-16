package container

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// fixture holds the host paths the tests' configurations mount: real
// directories under one temporary directory that TestMain makes once for the
// package, so every bind source exists and no check refuses it. root is
// resolved, so a test's expected argv names the path docker is given.
var fixture struct {
	root    string
	project string
	ref     string
	// sock is a directory holding socket, a regular file named docker.sock.
	sock   string
	socket string
	// binary is a regular file, the program a proxy sidecar mounts.
	binary string
}

// TestMain makes the fixture, runs the tests and removes the fixture.
func TestMain(m *testing.M) {
	os.Exit(runWithFixture(m))
}

// runWithFixture makes the fixture under a temporary directory, runs the
// tests and returns their exit code.
func runWithFixture(m *testing.M) int {
	dir, err := os.MkdirTemp("", "container-fixture-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fixture.root = root
	fixture.project = filepath.Join(root, "project")
	fixture.ref = filepath.Join(root, "ref")
	fixture.sock = filepath.Join(root, "sock")
	fixture.socket = filepath.Join(fixture.sock, "docker.sock")
	for _, d := range []string{fixture.project, fixture.ref, fixture.sock} {
		if err := os.Mkdir(d, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if err := os.WriteFile(fixture.socket, nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fixture.binary = filepath.Join(root, "agentworkspace-proxy")
	if err := os.WriteFile(fixture.binary, nil, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// setHost replaces the host's view for one test, and restores the real one
// when the test ends: the home directory, the docker sockets the usual paths
// name, and the environment, where an absent key is unset.
func setHost(t *testing.T, home func() (string, error), sockets []string, env map[string]string) {
	t.Helper()
	saved := host
	t.Cleanup(func() { host = saved })
	host = hostEnv{
		home:    home,
		sockets: sockets,
		lookup: func(key string) (string, bool) {
			v, ok := env[key]
			return v, ok
		},
	}
}

// homeAt is a home directory function for setHost, giving dir.
func homeAt(dir string) func() (string, error) {
	return func() (string, error) { return dir, nil }
}

// resolvedTempDir is a new temporary directory with its symbolic links
// followed, so a path the test builds from it is the one a check resolves to.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// typical is a valid configuration with every part in use: a sandbox, a
// read-write project, a read-only reference, a volume, two tmpfs paths,
// environment, labels and limits. Its bind sources are the fixture's.
func typical() Config {
	return Config{
		Image:   "example.com/tools:1.2",
		Runtime: RuntimeRunsc,
		User:    "1000:1000",
		Name:    "aw-place",
		WorkDir: "/work",
		Env:     []string{"HOME=/home/box", "GOFLAGS=-mod=readonly"},
		Mounts: []Mount{
			{Source: fixture.project, Target: "/work"},
			{Source: fixture.ref, Target: "/ref", ReadOnly: true},
			{Source: "gocache", Target: "/home/box/.cache", Volume: true, Role: workspace.RoleCache},
		},
		Tmpfs:   []Tmpfs{{Path: "/tmp"}, {Path: "/home/box"}},
		Network: Network{Mode: NetworkNone},
		Limits:  Limits{CPUs: 1.5, MemoryBytes: 2147483648, PIDs: 256},
		Labels:  map[string]string{"dax.place": "project", "a": "b"},
	}
}

func TestValidate(t *testing.T) {
	// The home directory is a real one under a temporary directory, with a
	// project in it; the docker socket is the fixture's, named by DOCKER_HOST.
	home := resolvedTempDir(t)
	project := filepath.Join(home, "src", "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	setHost(t, homeAt(home), nil, map[string]string{"DOCKER_HOST": "unix://" + fixture.socket})
	tests := []struct {
		name   string
		change func(*Config)
		// want is a fragment of the error Validate reports; empty means
		// the configuration is valid.
		want string
	}{
		{name: "typical", change: func(*Config) {}},
		{name: "no labels, no env, no mounts", change: func(c *Config) { c.Labels, c.Env, c.Mounts, c.Tmpfs = nil, nil, nil, nil }},
		{name: "runtime name for kata", change: func(c *Config) { c.Runtime, c.RuntimeName = RuntimeKata, "kata-qemu" }},
		{name: "runtime name of runc under runc", change: func(c *Config) { c.Runtime, c.RuntimeName = RuntimeRunc, "io.containerd.runc.v2" }},
		{name: "runtime name of runsc, Runtime runc", change: func(c *Config) { c.Runtime, c.RuntimeName = RuntimeRunc, "runsc" }, want: `runtime name "runsc" is the runsc runtime, not "runc"`},
		{name: "runtime name of runc, Runtime runsc", change: func(c *Config) { c.RuntimeName = "io.containerd.runc.v2" }, want: `runtime name "io.containerd.runc.v2" is the runc runtime, not "runsc"`},
		{name: "runtime name of kata, Runtime runsc", change: func(c *Config) { c.RuntimeName = "io.containerd.kata.v2" }, want: `is the kata runtime, not "runsc"`},
		{name: "no image", change: func(c *Config) { c.Image = "" }, want: "image is required"},
		{name: "image that starts with a dash", change: func(c *Config) { c.Image = "-x" }, want: `image "-x" is not an image reference`},
		{name: "image with white space", change: func(c *Config) { c.Image = "a b" }, want: `image "a b" is not an image reference`},
		{name: "no name", change: func(c *Config) { c.Name = "" }, want: "name is required"},
		{name: "name with a space", change: func(c *Config) { c.Name = "a b" }, want: `name "a b" is not a container name`},
		{name: "name of one character", change: func(c *Config) { c.Name = "a" }, want: `name "a" is not a container name`},
		{name: "name of two characters", change: func(c *Config) { c.Name = "ab" }},
		{name: "no runtime", change: func(c *Config) { c.Runtime = "" }, want: `runtime "" is not runsc, kata or runc`},
		{name: "runtime none", change: func(c *Config) { c.Runtime = "none" }, want: `runtime "none" is not runsc, kata or runc`},
		{name: "runtime name that starts with a dash", change: func(c *Config) { c.RuntimeName = "-x" }, want: `runtime name "-x" is not a docker runtime name`},
		{name: "user without a group", change: func(c *Config) { c.User = "1000" }, want: `user "1000" is not uid:gid`},
		{name: "user with a sign", change: func(c *Config) { c.User = "+1:1" }, want: `user "+1:1" is not uid:gid`},
		{name: "user by name", change: func(c *Config) { c.User = "box:box" }, want: `user "box:box" is not uid:gid`},
		{name: "user is root", change: func(c *Config) { c.User = "0:0" }, want: `user "0:0" is uid 0, root`},
		{name: "user is root with zeros", change: func(c *Config) { c.User = "00:1000" }, want: `user "00:1000" is uid 0, root`},
		{name: "group 0 under a user", change: func(c *Config) { c.User = "1000:0" }, want: `user "1000:0" is gid 0, root's group`},
		{name: "group 00 under a user", change: func(c *Config) { c.User = "1000:00" }, want: `user "1000:00" is gid 0, root's group`},
		{name: "no work directory", change: func(c *Config) { c.WorkDir = "" }, want: "workdir"},
		{name: "relative work directory", change: func(c *Config) { c.WorkDir = "work" }, want: `workdir "work" is not`},
		{name: "unclean work directory", change: func(c *Config) { c.WorkDir = "/work/../x" }, want: `workdir "/work/../x" is not`},
		{name: "no network", change: func(c *Config) { c.Network = Network{} }, want: `network mode "" is not none`},
		{name: "network allow without a proxy", change: func(c *Config) { c.Network.Mode = NetworkAllow; c.Network.Hosts = []string{"example.com"} }, want: "network allow needs a proxy"},
		{name: "network hosts beside none", change: func(c *Config) { c.Network.Hosts = []string{"example.com"} }, want: "need an allow mode"},
		{name: "env without a value", change: func(c *Config) { c.Env = []string{"NOEQUALS"} }, want: `environment entry 0 has no '=', so it is not NAME=value`},
		{name: "env with a bad name", change: func(c *Config) { c.Env = []string{"1BAD=x"} }, want: `environment entry named "1BAD" is not NAME=value`},
		{name: "env with no name", change: func(c *Config) { c.Env = []string{"=x"} }, want: `environment entry named "" is not NAME=value`},
		{name: "env value with an equals sign", change: func(c *Config) { c.Env = []string{"A=b=c"} }},
		{name: "tmpfs relative", change: func(c *Config) { c.Tmpfs = []Tmpfs{{Path: "tmp"}} }, want: `tmpfs "tmp" is not`},
		{name: "tmpfs with a colon", change: func(c *Config) { c.Tmpfs = []Tmpfs{{Path: "/a:b"}} }, want: `tmpfs "/a:b" is not`},
		{name: "tmpfs with a size", change: func(c *Config) { c.Tmpfs[0].SizeBytes = 1 << 20 }},
		{name: "tmpfs with a negative size", change: func(c *Config) { c.Tmpfs[0].SizeBytes = -1 }, want: `tmpfs "/tmp": size -1 bytes is negative`},
		{name: "tmpfs with a sticky mode", change: func(c *Config) { c.Tmpfs[0].Mode = os.ModeSticky | 0o700 }},
		{name: "tmpfs with a directory bit", change: func(c *Config) { c.Tmpfs[0].Mode = os.ModeDir | 0o755 }, want: `tmpfs "/tmp": mode d`},
		{name: "mount target relative", change: func(c *Config) { c.Mounts[0].Target = "work" }, want: `mount target "work" is not`},
		{name: "mount target with a comma", change: func(c *Config) { c.Mounts[0].Target = "/a,b" }, want: `mount target "/a,b" is not`},
		{name: "mount with no source", change: func(c *Config) { c.Mounts[0].Source = "" }, want: `mount "/work" has no source`},
		{name: "bind source relative", change: func(c *Config) { c.Mounts[0].Source = "project" }, want: `source "project" is not an absolute host path`},
		{name: "bind source with a colon", change: func(c *Config) { c.Mounts[0].Source = "/a:b" }, want: `source "/a:b" is not an absolute host path`},
		{name: "bind source with a quote", change: func(c *Config) { c.Mounts[0].Source = `/a"b` }, want: `source "/a\"b" is not an absolute host path`},
		{name: "bind source does not exist", change: func(c *Config) { c.Mounts[0].Source = fixture.root + "/missing" }, want: "does not exist"},
		{name: "bind source under the home directory", change: func(c *Config) { c.Mounts[0].Source = project }},
		{name: "bind source is the home directory", change: func(c *Config) { c.Mounts[0].Source = home + "/" }, want: `is refused: the user's home directory`},
		{name: "bind source holds the home directory", change: func(c *Config) { c.Mounts[0].Source = filepath.Dir(home) }, want: "a directory holding it"},
		{name: "bind source is the root", change: func(c *Config) { c.Mounts[0].Source = "/" }, want: `source "/" is refused: the root directory`},
		{name: "bind source is the root, unclean", change: func(c *Config) { c.Mounts[0].Source = "//" }, want: `source "//" is refused: the root directory`},
		{name: "bind source is docker's socket", change: func(c *Config) { c.Mounts[0].Source = fixture.socket }, want: "a docker socket"},
		{name: "bind source holds docker's socket", change: func(c *Config) { c.Mounts[0].Source = fixture.sock }, want: "a docker socket"},
		{name: "volume name that is a path", change: func(c *Config) { c.Mounts[2].Source = "/srv/x" }, want: `volume source "/srv/x" is not a volume name`},
		{name: "volume name with a comma", change: func(c *Config) { c.Mounts[2].Source = "a,b" }, want: `volume source "a,b" is not a volume name`},
		{name: "volume name of one character", change: func(c *Config) { c.Mounts[2].Source = "g" }, want: `volume source "g" is not a volume name`},
		{name: "mount target with a quote", change: func(c *Config) { c.Mounts[0].Target = `/a"b` }, want: `mount target "/a\"b" is not`},
		{name: "two mounts at one target", change: func(c *Config) { c.Mounts[1].Target = "/work" }, want: `container path "/work" is given twice`},
		{name: "a mount and a tmpfs at one path", change: func(c *Config) { c.Tmpfs = []Tmpfs{{Path: "/work"}} }, want: `container path "/work" is given twice`},
		{name: "a tmpfs with a quote", change: func(c *Config) { c.Tmpfs = []Tmpfs{{Path: `/a"b`}} }, want: `tmpfs "/a\"b" is not`},
		{name: "workdir with a quote", change: func(c *Config) { c.WorkDir = `/a"b` }, want: `workdir "/a\"b" is not`},
		{name: "mount role tmp", change: func(c *Config) { c.Mounts[0].Role = workspace.RoleTmp }, want: `role "tmp" is not project, cache or state`},
		{name: "mount role bogus", change: func(c *Config) { c.Mounts[0].Role = "bogus" }, want: `role "bogus" is not`},
		{name: "cpus zero", change: func(c *Config) { c.Limits.CPUs = 0 }, want: "cpus 0 is not positive"},
		{name: "cpus not a number", change: func(c *Config) { c.Limits.CPUs = math.NaN() }, want: "cpus NaN is not positive"},
		{name: "memory zero", change: func(c *Config) { c.Limits.MemoryBytes = 0 }, want: "memory 0 bytes is not positive"},
		{name: "pids negative", change: func(c *Config) { c.Limits.PIDs = -1 }, want: "pids -1 is not positive"},
		{name: "label with no key", change: func(c *Config) { c.Labels = map[string]string{"": "x"} }, want: "label key is empty"},
		{name: "label key with an equals sign", change: func(c *Config) { c.Labels = map[string]string{"a=b": "x"} }, want: `label key "a=b" holds '='`},
		{name: "label key that is the container label", change: func(c *Config) { c.Labels = map[string]string{label: "0"} }, want: "is reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			tt.change(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	c := typical()
	c.Image, c.Name = "", ""
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "image is required") || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("Validate() = %v, want both the image and the name reported", err)
	}
}

// TestBindSources runs the bind check over real trees: a link to the home
// directory, to its parent, to the root and to a socket is refused, as are a
// directory holding a socket and a missing path. A project under the home
// directory is allowed when it is given by its resolved path; a link to it is
// refused, with the resolved path named.
func TestBindSources(t *testing.T) {
	root := resolvedTempDir(t)
	home := filepath.Join(root, "home")
	project := filepath.Join(home, "src", "project")
	sockDir := filepath.Join(root, "docker")
	sock := filepath.Join(sockDir, "docker.sock")
	for _, d := range []string{project, sockDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"project-link": project,
		"home-link":    home,
		"root-link":    "/",
		"socket-link":  sock,
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	setHost(t, homeAt(home), nil, map[string]string{"DOCKER_HOST": "unix://" + sock})

	tests := []struct {
		name string
		src  string
		// want is a fragment of the refusal; empty means allowed, at resolved.
		want     string
		resolved string
	}{
		{name: "a project under home", src: project, resolved: project},
		{name: "a link to the project", src: filepath.Join(root, "project-link"), want: `give the resolved path "` + project + `"`},
		{name: "a link to home", src: filepath.Join(root, "home-link"), want: "the user's home directory"},
		{name: "home itself", src: home, want: "the user's home directory"},
		{name: "home's parent", src: root, want: "a directory holding it"},
		{name: "a link to the root", src: filepath.Join(root, "root-link"), want: "the root directory"},
		{name: "a link to the docker socket", src: filepath.Join(root, "socket-link"), want: "a docker socket"},
		{name: "the docker socket's directory", src: sockDir, want: "a docker socket"},
		{name: "a missing path", src: filepath.Join(root, "missing"), want: "does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Mount{Source: tt.src, Target: "/b"}.source()
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("source() = %q, %v; want a refusal containing %q", got, err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("source() = %v, want %q", err, tt.resolved)
			}
			if got != tt.resolved {
				t.Fatalf("source() = %q, want %q", got, tt.resolved)
			}
			flags, err := Mount{Source: tt.src, Target: "/b"}.flags()
			if err != nil {
				t.Fatalf("flags() = %v", err)
			}
			argvEqual(t, flags, []string{"--mount", "type=bind,src=" + tt.resolved + ",dst=/b"})
		})
	}

	// The builders refuse a link, and mount the resolved path given in its
	// place, and refuse a refused one.
	c := typical()
	c.Mounts[0].Source = filepath.Join(root, "project-link")
	if _, err := c.RunArgs(); err == nil || !strings.Contains(err.Error(), "the resolved path") {
		t.Errorf("RunArgs mounted a link: %v", err)
	}
	c.Mounts[0].Source = project
	if got := built(t)(c.RunArgs()); !slices.Contains(got, "type=bind,src="+project+",dst=/work") {
		t.Errorf("RunArgs does not mount the resolved project: %q", got)
	}
	c.Mounts[0].Source = filepath.Join(root, "home-link")
	if _, err := c.RunArgs(); err == nil {
		t.Error("RunArgs mounted a link to home")
	}
	if _, err := c.OneShotArgs([]string{"true"}); err == nil {
		t.Error("OneShotArgs mounted a link to home")
	}
}

// TestRefusedSource pins which resolved paths a bind may not take, on the
// strings alone: the system trees and what lies under them, the home
// directory and its parents, the root, and the docker sockets. A path that
// only shares a prefix with one of them is allowed.
func TestRefusedSource(t *testing.T) {
	home := resolvedTempDir(t)
	setHost(t, homeAt(home), []string{"/srv/docker/docker.sock"}, nil)
	holds := "a directory holding it"
	socket := "a docker socket"
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"the root", "/", "the root directory"},
		{"home", home, holds},
		{"home's parent", filepath.Dir(home), holds},
		{"a directory under home", filepath.Join(home, "src"), ""},
		{"a sibling of home", home + "x", ""},
		{"run", "/run", "a system directory: /run"},
		{"under run", "/run/user/1000", "a system directory: /run"},
		{"a sibling of run", "/runner", ""},
		{"var run", "/var/run", "a system directory: /var/run"},
		{"under var run", "/var/run/x", "a system directory: /var/run"},
		{"proc", "/proc", "a system directory: /proc"},
		{"under proc", "/proc/self", "a system directory: /proc"},
		{"sys", "/sys/kernel", "a system directory: /sys"},
		{"dev", "/dev/shm", "a system directory: /dev"},
		{"a sibling of dev", "/devices", ""},
		{"a plain tree", "/srv/project", ""},
		{"a directory holding a socket", "/srv/docker", socket},
		{"a socket", "/srv/docker/docker.sock", socket},
		{"a sibling of a socket's directory", "/srv/docker2", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := refusedSource(tt.src)
			if tt.want == "" {
				if got != "" {
					t.Fatalf("refusedSource(%q) = %q, want allowed", tt.src, got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("refusedSource(%q) = %q, want %q", tt.src, got, tt.want)
			}
		})
	}
}

// TestSystemTreesThroughLinks: a system tree that is itself a link (macOS's
// /var/run is one, to /private/var/run) refuses what lies under the path it
// resolves to, as it refuses what lies under its own name.
func TestSystemTreesThroughLinks(t *testing.T) {
	root := resolvedTempDir(t)
	target := filepath.Join(root, "target")
	tree := filepath.Join(root, "tree")
	home := filepath.Join(root, "home")
	for _, d := range []string{target, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, tree); err != nil {
		t.Fatal(err)
	}
	saved := systemTrees
	systemTrees = []string{tree}
	t.Cleanup(func() { systemTrees = saved })
	setHost(t, homeAt(home), nil, nil)
	tests := []struct {
		name string
		src  string
		want string // a fragment of the refusal; empty means allowed
	}{
		{"under the tree's name", filepath.Join(tree, "x"), "a system directory: " + tree},
		{"under the tree's target", filepath.Join(target, "x"), "a system directory: " + tree},
		{"the tree's target", target, "a system directory: " + tree},
		{"a sibling of the target", target + "x", ""},
		{"a plain tree", filepath.Join(root, "other"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := refusedSource(tt.src)
			if tt.want == "" {
				if got != "" {
					t.Fatalf("refusedSource(%q) = %q, want allowed", tt.src, got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("refusedSource(%q) = %q, want %q", tt.src, got, tt.want)
			}
		})
	}
}

// TestRefusedSourceWithoutHome: when the home directory cannot be found or
// resolved, every bind is refused, as none can be checked.
func TestRefusedSourceWithoutHome(t *testing.T) {
	tests := []struct {
		name string
		home func() (string, error)
		want string
	}{
		{"no home directory", func() (string, error) { return "", errors.New("no home") }, "the home directory is unknown"},
		{"a home directory that is not there", homeAt(filepath.Join(t.TempDir(), "gone")), "the home directory cannot be resolved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHost(t, tt.home, nil, nil)
			if got := refusedSource("/srv/project"); !strings.Contains(got, tt.want) {
				t.Fatalf("refusedSource() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDockerSocketRefusals pins which paths a docker socket is found at: the
// usual ones, DOCKER_HOST's path when it is unix://, and XDG_RUNTIME_DIR's
// docker.sock. A socket that is a link is refused by the directory of its
// target as well as by the directory of its name.
func TestDockerSocketRefusals(t *testing.T) {
	root := resolvedTempDir(t)
	home := filepath.Join(root, "home")
	real := filepath.Join(root, "real")
	linkDir := filepath.Join(root, "links")
	missing := filepath.Join(root, "missing")
	for _, d := range []string{home, real, linkDir, missing} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sock := filepath.Join(real, "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sock, filepath.Join(linkDir, "docker.sock")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		sockets []string
		env     map[string]string
		src     string
		refused bool
	}{
		{name: "DOCKER_HOST names a socket in the source", env: map[string]string{"DOCKER_HOST": "unix://" + sock}, src: real, refused: true},
		{name: "XDG_RUNTIME_DIR holds the socket", env: map[string]string{"XDG_RUNTIME_DIR": real}, src: real, refused: true},
		{name: "a usual path holds the socket", sockets: []string{sock}, src: real, refused: true},
		{name: "DOCKER_HOST over tcp names no socket", env: map[string]string{"DOCKER_HOST": "tcp://" + sock}, src: real},
		{name: "DOCKER_HOST alone with no path", env: map[string]string{"DOCKER_HOST": "unix://"}, src: real},
		{name: "no socket named", src: real},
		{name: "a sibling of the socket's directory", env: map[string]string{"DOCKER_HOST": "unix://" + sock}, src: real + "x"},
		{name: "a link to the socket, source holds the link", env: map[string]string{"DOCKER_HOST": "unix://" + filepath.Join(linkDir, "docker.sock")}, src: linkDir, refused: true},
		{name: "a link to the socket, source holds the target", env: map[string]string{"DOCKER_HOST": "unix://" + filepath.Join(linkDir, "docker.sock")}, src: real, refused: true},
		{name: "a socket not yet made, its directory named", env: map[string]string{"DOCKER_HOST": "unix://" + filepath.Join(missing, "docker.sock")}, src: missing, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHost(t, homeAt(home), tt.sockets, tt.env)
			got := refusedSource(tt.src)
			if refused := got != ""; refused != tt.refused {
				t.Fatalf("refusedSource(%q) = %q, want refused %v", tt.src, got, tt.refused)
			}
		})
	}
}

func TestPlace(t *testing.T) {
	tests := []struct {
		name    string
		runtime Runtime
		want    workspace.Runtime
	}{
		{"runsc", RuntimeRunsc, workspace.RuntimeRunsc},
		{"kata", RuntimeKata, workspace.RuntimeKata},
		{"runc", RuntimeRunc, workspace.RuntimeRunc},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			c.Runtime = tt.runtime
			p := c.Place()
			if err := p.Validate(); err != nil {
				t.Fatalf("Place().Validate() = %v", err)
			}
			want := workspace.Place{
				Isolation: &workspace.Isolation{Source: workspace.SourceMade, Runtime: tt.want, User: "1000:1000"},
				Network:   &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
				Files: &workspace.Files{Source: workspace.SourceMade, Mounts: []workspace.Mount{
					{Path: "/work", Access: workspace.AccessRW, Role: workspace.RoleProject},
					{Path: "/ref", Access: workspace.AccessRO, Role: workspace.RoleProject},
					{Path: "/home/box/.cache", Access: workspace.AccessRW, Role: workspace.RoleCache},
					{Path: "/tmp", Access: workspace.AccessRW, Role: workspace.RoleTmp},
					{Path: "/home/box", Access: workspace.AccessRW, Role: workspace.RoleTmp},
				}},
				Limits: &workspace.Limits{Source: workspace.SourceMade, CPUs: 1.5, MemoryBytes: 2147483648, PIDs: 256},
			}
			if !reflect.DeepEqual(p, want) {
				t.Fatalf("Place() =\n%+v\nwant\n%+v", p, want)
			}
		})
	}
}

func TestPlaceWithNoMountsOrTmpfs(t *testing.T) {
	c := typical()
	c.Mounts, c.Tmpfs = nil, nil
	p := c.Place()
	if err := p.Validate(); err != nil {
		t.Fatalf("Place().Validate() = %v", err)
	}
	if p.Files == nil || p.Files.Source != workspace.SourceMade || len(p.Files.Mounts) != 0 {
		t.Fatalf("Files = %+v, want made with no mounts", p.Files)
	}
}
