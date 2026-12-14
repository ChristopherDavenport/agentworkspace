package container

import (
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// typical is a valid configuration with every part in use: a sandbox, a
// read-write project, a read-only reference, a volume, two tmpfs paths,
// environment, labels and limits.
func typical() Config {
	return Config{
		Image:   "example.com/tools:1.2",
		Runtime: RuntimeRunsc,
		User:    "1000:1000",
		Name:    "aw-place",
		WorkDir: "/work",
		Env:     []string{"HOME=/home/box", "GOFLAGS=-mod=readonly"},
		Mounts: []Mount{
			{Source: "/srv/project", Target: "/work"},
			{Source: "/srv/ref", Target: "/ref", ReadOnly: true},
			{Source: "gocache", Target: "/home/box/.cache", Volume: true, Role: workspace.RoleCache},
		},
		Tmpfs:   []Tmpfs{{Path: "/tmp"}, {Path: "/home/box"}},
		Network: Network{Mode: NetworkNone},
		Limits:  Limits{CPUs: 1.5, MemoryBytes: 2147483648, PIDs: 256},
		Labels:  map[string]string{"dax.place": "project", "a": "b"},
	}
}

func TestValidate(t *testing.T) {
	// The home directory is the one a bind of it is refused for.
	t.Setenv("HOME", "/home/tester")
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
		{name: "group 0 under a user", change: func(c *Config) { c.User = "1000:0" }},
		{name: "no work directory", change: func(c *Config) { c.WorkDir = "" }, want: "workdir"},
		{name: "relative work directory", change: func(c *Config) { c.WorkDir = "work" }, want: `workdir "work" is not`},
		{name: "unclean work directory", change: func(c *Config) { c.WorkDir = "/work/../x" }, want: `workdir "/work/../x" is not`},
		{name: "no network", change: func(c *Config) { c.Network = Network{} }, want: `network mode "" is not none`},
		{name: "network allow", change: func(c *Config) { c.Network.Mode = "allow" }, want: `network mode "allow" is not none`},
		{name: "network hosts beside none", change: func(c *Config) { c.Network.Hosts = []string{"example.com"} }, want: "need an allow mode"},
		{name: "env without a value", change: func(c *Config) { c.Env = []string{"NOEQUALS"} }, want: `environment entry "NOEQUALS" is not NAME=value`},
		{name: "env with a bad name", change: func(c *Config) { c.Env = []string{"1BAD=x"} }, want: `environment entry "1BAD=x" is not NAME=value`},
		{name: "env with no name", change: func(c *Config) { c.Env = []string{"=x"} }, want: `environment entry "=x" is not NAME=value`},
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
		{name: "volume name that is a path", change: func(c *Config) { c.Mounts[2].Source = "/srv/x" }, want: `volume source "/srv/x" is not a volume name`},
		{name: "volume name with a comma", change: func(c *Config) { c.Mounts[2].Source = "a,b" }, want: `volume source "a,b" is not a volume name`},
		{name: "volume name of one character", change: func(c *Config) { c.Mounts[2].Source = "g" }, want: `volume source "g" is not a volume name`},
		{name: "bind source is the root", change: func(c *Config) { c.Mounts[0].Source = "/" }, want: `source "/" is refused: the root directory`},
		{name: "bind source is the root, unclean", change: func(c *Config) { c.Mounts[0].Source = "//" }, want: `source "//" is refused: the root directory`},
		{name: "bind source is the home directory", change: func(c *Config) { c.Mounts[0].Source = "/home/tester/" }, want: `is refused: the user's home directory`},
		{name: "bind source is docker's socket", change: func(c *Config) { c.Mounts[0].Source = "/var/run/docker.sock" }, want: "a docker socket"},
		{name: "bind source ends in docker.sock", change: func(c *Config) { c.Mounts[0].Source = "/srv/x/docker.sock" }, want: "a docker socket"},
		{name: "bind source with a quote", change: func(c *Config) { c.Mounts[0].Source = `/a"b` }, want: `source "/a\"b" is not an absolute host path`},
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
		{name: "label key that is the config label", change: func(c *Config) { c.Labels = map[string]string{configLabel: "0"} }, want: "is reserved"},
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
