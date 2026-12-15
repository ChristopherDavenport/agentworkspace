package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeDockerScript is a docker for the CLI's tests. It writes its arguments to
// standard output and to standard error, copies standard input to standard
// output when its first argument is stdin, replaces itself with sleep when
// the first argument is sleep, and otherwise exits with its first argument as
// the code.
const fakeDockerScript = `#!/bin/sh
echo "out: $*"
echo "err: $*" >&2
case "$1" in
  stdin) cat ;;
  sleep) exec sleep 30 ;;
  *) exit "$1" ;;
esac
`

// installFakeDocker puts the fake docker first on PATH, in a directory of the
// test's own.
func installFakeDocker(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestCLIRun runs the CLI against the fake docker: the exit code is the
// process's, a code is not an error, and standard output and standard error
// reach their writers apart, with standard input fed to the command.
func TestCLIRun(t *testing.T) {
	installFakeDocker(t)
	tests := []struct {
		name     string
		args     []string
		stdin    string
		wantExit int
		wantOut  string
		wantErr  string
	}{
		{name: "exit 0", args: []string{"0"}, wantExit: 0, wantOut: "out: 0\n", wantErr: "err: 0\n"},
		{name: "exit 3 is a code, not an error", args: []string{"3"}, wantExit: 3, wantOut: "out: 3\n", wantErr: "err: 3\n"},
		{name: "stdin is copied to stdout", args: []string{"stdin"}, stdin: "hello\n", wantExit: 0,
			wantOut: "out: stdin\nhello\n", wantErr: "err: stdin\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			var in io.Reader
			if tt.stdin != "" {
				in = strings.NewReader(tt.stdin)
			}
			exit, err := CLI{}.Run(context.Background(), tt.args, in, &out, &errOut)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if exit != tt.wantExit {
				t.Errorf("exit = %d, want %d", exit, tt.wantExit)
			}
			if out.String() != tt.wantOut {
				t.Errorf("stdout = %q, want %q", out.String(), tt.wantOut)
			}
			if errOut.String() != tt.wantErr {
				t.Errorf("stderr = %q, want %q", errOut.String(), tt.wantErr)
			}
		})
	}
}

// TestCLIRunWithNilWriters: nil writers discard what the command prints.
func TestCLIRunWithNilWriters(t *testing.T) {
	installFakeDocker(t)
	exit, err := CLI{}.Run(context.Background(), []string{"0"}, nil, nil, nil)
	if err != nil || exit != 0 {
		t.Fatalf("exit %d, err %v", exit, err)
	}
}

// TestCLIRunCancelled: when the context ends, the docker command is ended and
// the call returns -1 with the context's error, at once rather than when the
// command would have exited.
func TestCLIRunCancelled(t *testing.T) {
	installFakeDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	exit, err := CLI{}.Run(ctx, []string{"sleep"}, nil, nil, nil)
	if exit != -1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exit %d, err %v; want -1 and the deadline", exit, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the cancelled command held the call for %s", d)
	}
}

// TestCLIExitWithAHeldPipe: docker's exit code is its result even when a
// process it started holds its standard output past the wait delay
// (exec.ErrWaitDelay). The held cases keep the pipe open after docker exits,
// so each takes about the wait delay.
func TestCLIExitWithAHeldPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake docker is a shell script")
	}
	tests := []struct {
		name     string
		script   string
		wantExit int
	}{
		{"exit 0, a pipe held past the wait delay", "(sleep 7) &\necho out\nexit 0\n", 0},
		{"exit 3, a pipe held past the wait delay", "(sleep 7) &\necho out\nexit 3\n", 3},
		{"exit 3 at once", "echo out\nexit 3\n", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "docker")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+tt.script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			exit, err := CLI{}.Run(context.Background(), []string{"version"}, nil, nil, nil)
			if err != nil || exit != tt.wantExit {
				t.Fatalf("Run = exit %d, err %v; want exit %d and no error", exit, err, tt.wantExit)
			}
		})
	}
}

// TestCLIRunWithoutDocker: a docker that is not on PATH is an error, with
// exit -1 and the subcommand named.
func TestCLIRunWithoutDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	exit, err := CLI{}.Run(context.Background(), []string{"ps", "-a"}, nil, nil, nil)
	if exit != -1 || err == nil || !strings.Contains(err.Error(), "docker ps") {
		t.Fatalf("exit %d, err %v; want -1 and an error naming docker ps", exit, err)
	}
}
