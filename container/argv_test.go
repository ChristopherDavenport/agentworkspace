package container

import (
	"slices"
	"testing"
)

// argvEqual fails the test when got is not want, showing both.
func argvEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("argv =\n%q\nwant\n%q", got, want)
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
		"--tmpfs", "/tmp:exec", "--tmpfs", "/home/box:exec",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "none",
		"-v", "/srv/project:/work",
		"-v", "/srv/ref:/ref:ro",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"example.com/tools:1.2", "sleep", "infinity",
	}
	argvEqual(t, typical().RunArgs(), want)
}

func TestOneShotArgs(t *testing.T) {
	want := []string{
		"run", "--rm", "-i", "--init",
		"--label", "io.github.christopherdavenport.agentworkspace.container=1",
		"--label", "a=b", "--label", "dax.place=project",
		"--runtime", "runsc", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--tmpfs", "/tmp:exec", "--tmpfs", "/home/box:exec",
		"-e", "HOME=/home/box", "-e", "GOFLAGS=-mod=readonly",
		"--memory", "2147483648", "--memory-swap", "2147483648",
		"--cpus", "1.5", "--pids-limit", "256",
		"--network", "none",
		"-v", "/srv/project:/work",
		"-v", "/srv/ref:/ref:ro",
		"--mount", "type=volume,src=gocache,dst=/home/box/.cache",
		"-w", "/work",
		"--ulimit", "nproc=256:256",
		"example.com/tools:1.2", "go", "version",
	}
	argvEqual(t, typical().OneShotArgs([]string{"go", "version"}), want)
}

func TestExecArgv(t *testing.T) {
	c := typical()
	tests := []struct {
		name string
		argv []string
		env  []string
		dir  string
		want []string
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
		{
			name: "no argv",
			want: []string{"docker", "exec", "-i", "--user", "1000:1000", "-w", "/work", "aw-place"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argvEqual(t, c.ExecArgv(tt.argv, tt.env, tt.dir), tt.want)
		})
	}
}

func TestMountFlags(t *testing.T) {
	tests := []struct {
		name  string
		mount Mount
		want  []string
	}{
		{"bind read-write", Mount{Source: "/a", Target: "/b"}, []string{"-v", "/a:/b"}},
		{"bind read-only", Mount{Source: "/a", Target: "/b", ReadOnly: true}, []string{"-v", "/a:/b:ro"}},
		{"volume read-write", Mount{Source: "v", Target: "/b", Volume: true}, []string{"--mount", "type=volume,src=v,dst=/b"}},
		{"volume read-only", Mount{Source: "v", Target: "/b", Volume: true, ReadOnly: true}, []string{"--mount", "type=volume,src=v,dst=/b,readonly"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argvEqual(t, tt.mount.flags(), tt.want)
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
			for _, args := range [][]string{c.RunArgs(), c.OneShotArgs([]string{"true"})} {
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
