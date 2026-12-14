package container

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// argvEqual fails the test when got is not want, showing both.
func argvEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("argv =\n%q\nwant\n%q", got, want)
	}
}

// built is the argv of a builder that must not fail, failing the test when
// it does: built(t)(c.RunArgs()).
func built(t *testing.T) func([]string, error) []string {
	return func(args []string, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatalf("builder: %v", err)
		}
		return args
	}
}

// flagValue is the argument after the first flag in args, or "" if none.
func flagValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestRunArgs(t *testing.T) {
	want := []string{
		"run", "-d", "--init", "--name", "aw-place",
		"--label", "io.github.christopherdavenport.agentworkspace.container=1",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runsc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--log-driver", "none",
		"--tmpfs", "/tmp:exec,mode=1777", "--tmpfs", "/home/box:exec,mode=1777",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "none",
		"--mount", "type=bind,src=" + fixture.project + ",dst=/work",
		"--mount", "type=bind,src=" + fixture.ref + ",dst=/ref,readonly",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache,volume-nocopy",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"--label", configLabel + "=" + typical().configHash(),
		"--entrypoint", "sleep", "example.com/tools:1.2", "infinity",
	}
	argvEqual(t, built(t)(typical().RunArgs()), want)

	bad := typical()
	bad.Network.Hosts = []string{"example.com"}
	if _, err := bad.RunArgs(); err == nil {
		t.Fatal("RunArgs of an invalid configuration gave argv")
	}
}

func TestOneShotArgs(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--init", "--name", "aw-place",
		"--label", "io.github.christopherdavenport.agentworkspace.container=1",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runsc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--log-driver", "none",
		"--tmpfs", "/tmp:exec,mode=1777", "--tmpfs", "/home/box:exec,mode=1777",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "none",
		"--mount", "type=bind,src=" + fixture.project + ",dst=/work",
		"--mount", "type=bind,src=" + fixture.ref + ",dst=/ref,readonly",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache,volume-nocopy",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"--label", configLabel + "=" + typical().configHash(),
		"--entrypoint", "go", "example.com/tools:1.2", "version",
	}
	argvEqual(t, built(t)(typical().OneShotArgs([]string{"go", "version"})), want)

	// argv[0] is the entrypoint alone; the rest are its arguments, which
	// docker takes after the image.
	got := built(t)(typical().OneShotArgs([]string{"sh", "-c", "--", "echo hi"}))
	if i := slices.Index(got, "example.com/tools:1.2"); i < 0 || !slices.Equal(got[i:], []string{"example.com/tools:1.2", "-c", "--", "echo hi"}) {
		t.Fatalf("the image and its arguments are %q", got)
	}
	if flagValue(got, "--entrypoint") != "sh" {
		t.Fatalf("--entrypoint = %q, want sh", flagValue(got, "--entrypoint"))
	}

	for name, argv := range map[string][]string{"no argv": nil, "empty first word": {""}} {
		if _, err := typical().OneShotArgs(argv); err == nil {
			t.Errorf("%s: OneShotArgs gave argv", name)
		}
	}
	unnamed := typical()
	unnamed.Name = ""
	if _, err := unnamed.OneShotArgs([]string{"true"}); err == nil {
		t.Fatal("a one-shot with no name gave argv")
	}
	bad := typical()
	bad.User = "0:0"
	if _, err := bad.OneShotArgs([]string{"true"}); err == nil {
		t.Fatal("OneShotArgs of a root configuration gave argv")
	}
}

// TestConfigLabel pins the config label: the same configuration gives the
// same hash, any change to what docker is asked gives another, and the
// name, which a container is found by, does not change it.
func TestConfigLabel(t *testing.T) {
	base := typical()
	if base.configHash() != typical().configHash() {
		t.Fatal("the same configuration gave two hashes")
	}
	renamed := typical()
	renamed.Name = "other"
	if renamed.configHash() != base.configHash() {
		t.Fatal("the name changed the hash")
	}
	changed := typical()
	changed.Limits.MemoryBytes++
	if changed.configHash() == base.configHash() {
		t.Fatal("a changed memory limit kept the hash")
	}
	for name, args := range map[string][]string{
		"RunArgs":     built(t)(base.RunArgs()),
		"OneShotArgs": built(t)(base.OneShotArgs([]string{"true"})),
	} {
		n := 0
		for i, a := range args {
			if strings.HasPrefix(a, configLabel+"=") {
				n++
				if i == 0 || args[i-1] != "--label" {
					t.Errorf("%s: the config label is not a --label value", name)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s carries %d config labels, want 1", name, n)
		}
	}
}

func TestExecArgv(t *testing.T) {
	c := typical()
	tests := []struct {
		name    string
		argv    []string
		env     []string
		dir     string
		want    []string
		wantErr bool
	}{
		{
			name: "work directory and env",
			argv: []string{"go", "test", "./..."},
			env:  []string{"GOFLAGS=-mod=mod"},
			want: []string{"docker", "exec", "-i", "--user", "1000:1000", "-w", "/work", "-e", "GOFLAGS=-mod=mod", "aw-place", "go", "test", "./..."},
		},
		{
			name: "given directory, no env",
			argv: []string{"ls"},
			dir:  "/work/sub",
			want: []string{"docker", "exec", "-i", "--user", "1000:1000", "-w", "/work/sub", "aw-place", "ls"},
		},
		{name: "no argv", wantErr: true},
		{name: "empty argv", argv: []string{}, wantErr: true},
		{name: "env name only copies the host's variable", argv: []string{"ls"}, env: []string{"SECRET"}, wantErr: true},
		{name: "env with a bad name", argv: []string{"ls"}, env: []string{"1BAD=x"}, wantErr: true},
		{name: "env with no name", argv: []string{"ls"}, env: []string{"=x"}, wantErr: true},
		{name: "env value with an equals sign", argv: []string{"ls"}, env: []string{"A=b=c"},
			want: []string{"docker", "exec", "-i", "--user", "1000:1000", "-w", "/work", "-e", "A=b=c", "aw-place", "ls"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := c.ExecArgv(tt.argv, tt.env, tt.dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExecArgv error = %v, want error %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			argvEqual(t, got, tt.want)
		})
	}
}

// TestExecArgvChecksNameAndUser: ExecArgv refuses a container name and a user
// that Validate refuses, by the same rules, and gives argv for the valid ones.
func TestExecArgvChecksNameAndUser(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"no name", func(c *Config) { c.Name = "" }, "name is required"},
		{"a name of one character", func(c *Config) { c.Name = "a" }, `name "a" is not a container name`},
		{"a name with a space", func(c *Config) { c.Name = "a b" }, `name "a b" is not a container name`},
		{"no user", func(c *Config) { c.User = "" }, `user "" is not uid:gid`},
		{"a user by name", func(c *Config) { c.User = "box:box" }, `user "box:box" is not uid:gid`},
		{"a user that is uid 0", func(c *Config) { c.User = "0:1000" }, "is uid 0, root"},
		{"a user that is gid 0", func(c *Config) { c.User = "1000:0" }, "is gid 0, root's group"},
		{"a valid user and name", func(c *Config) { c.User = "1000:100"; c.Name = "ab" }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			tt.change(&c)
			_, err := c.ExecArgv([]string{"ls"}, nil, "")
			if tt.want == "" {
				if err != nil {
					t.Fatalf("ExecArgv() = %v, want argv", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ExecArgv() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestMountFlags(t *testing.T) {
	tests := []struct {
		name  string
		mount Mount
		want  []string
	}{
		{"bind read-write", Mount{Source: fixture.project, Target: "/b"}, []string{"--mount", "type=bind,src=" + fixture.project + ",dst=/b"}},
		{"bind read-only", Mount{Source: fixture.project, Target: "/b", ReadOnly: true}, []string{"--mount", "type=bind,src=" + fixture.project + ",dst=/b,readonly"}},
		{"volume read-write", Mount{Source: "v", Target: "/b", Volume: true}, []string{"--mount", "type=volume,src=v,dst=/b,volume-nocopy"}},
		{"volume read-only", Mount{Source: "v", Target: "/b", Volume: true, ReadOnly: true}, []string{"--mount", "type=volume,src=v,dst=/b,volume-nocopy,readonly"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.mount.flags()
			if err != nil {
				t.Fatalf("flags() = %v", err)
			}
			argvEqual(t, got, tt.want)
		})
	}
}

// TestTmpfsFlag pins the --tmpfs value: exec, the mode (1777 when none is
// given, the sticky bit kept), and the size when one is set.
func TestTmpfsFlag(t *testing.T) {
	tests := []struct {
		name  string
		tmpfs Tmpfs
		want  string
	}{
		{"zero mode is 01777", Tmpfs{Path: "/tmp"}, "/tmp:exec,mode=1777"},
		{"a mode with the sticky bit", Tmpfs{Path: "/t", Mode: os.ModeSticky | 0o700}, "/t:exec,mode=1700"},
		{"a mode without the sticky bit", Tmpfs{Path: "/t", Mode: 0o755}, "/t:exec,mode=755"},
		{"a size", Tmpfs{Path: "/t", SizeBytes: 1 << 20}, "/t:exec,mode=1777,size=1048576"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tmpfs.flag(); got != tt.want {
				t.Fatalf("flag() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestKataAnnotations pins the sizing a Kata container's VM takes from its
// annotations: the vCPUs are the CPUs rounded up (at least one) and the
// memory is the limit in MiB (at least one). The other runtimes get none.
func TestKataAnnotations(t *testing.T) {
	const vcpus = "io.katacontainers.config.hypervisor.default_vcpus="
	const mem = "io.katacontainers.config.hypervisor.default_memory="
	tests := []struct {
		name       string
		runtime    Runtime
		cpus       float64
		memory     int64
		wantVCPUs  string
		wantMemory string
	}{
		{"kata rounds the CPUs up", RuntimeKata, 1.5, 2147483648, "2", "2048"},
		{"kata at least one vCPU and one MiB", RuntimeKata, 0.25, 1, "1", "1"},
		{"runsc gets none", RuntimeRunsc, 1.5, 2147483648, "", ""},
		{"runc gets none", RuntimeRunc, 1.5, 2147483648, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			c.Runtime, c.Limits.CPUs, c.Limits.MemoryBytes = tt.runtime, tt.cpus, tt.memory
			args := built(t)(c.RunArgs())
			for _, prefix := range []string{vcpus, mem} {
				want := tt.wantVCPUs
				if prefix == mem {
					want = tt.wantMemory
				}
				var got string
				for i, a := range args {
					if strings.HasPrefix(a, prefix) {
						if i == 0 || args[i-1] != "--annotation" {
							t.Errorf("%s is not an --annotation value", a)
						}
						got = strings.TrimPrefix(a, prefix)
					}
				}
				if got != want {
					t.Errorf("annotation %s = %q, want %q", prefix, got, want)
				}
			}
			// Kata is sized by the annotations alone: --cpus and --memory
			// would resize its machine by hotplug.
			kata := tt.runtime == RuntimeKata
			for _, flag := range []string{"--cpus", "--memory", "--memory-swap"} {
				if slices.Contains(args, flag) == kata {
					t.Errorf("%s passed = %v under %s", flag, !kata, tt.runtime)
				}
			}
		})
	}
}

// TestRuntimeFlags pins each runtime's docker name and whether the process
// limit is a ulimit: a sandbox takes one, runc counts its processes on this
// machine's cgroup and does not.
func TestRuntimeFlags(t *testing.T) {
	tests := []struct {
		name        string
		runtime     Runtime
		runtimeName string
		wantRuntime string
		wantUlimit  bool
	}{
		{"runsc", RuntimeRunsc, "", "runsc", true},
		{"kata", RuntimeKata, "", "kata", true},
		{"kata under its own name", RuntimeKata, "kata-qemu", "kata-qemu", true},
		{"runc", RuntimeRunc, "", "runc", false},
		{"runc under its own name", RuntimeRunc, "io.containerd.runc.v2", "io.containerd.runc.v2", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			c.Runtime, c.RuntimeName = tt.runtime, tt.runtimeName
			for _, args := range [][]string{built(t)(c.RunArgs()), built(t)(c.OneShotArgs([]string{"true"}))} {
				if got := flagValue(args, "--runtime"); got != tt.wantRuntime {
					t.Errorf("--runtime = %q, want %q", got, tt.wantRuntime)
				}
				if got := flagValue(args, "--ulimit"); (got != "") != tt.wantUlimit || (tt.wantUlimit && got != "nproc=256:256") {
					t.Errorf("--ulimit = %q, want nproc=256:256 %v", got, tt.wantUlimit)
				}
			}
		})
	}
}
