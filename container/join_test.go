package container

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

func TestJoinOutput(t *testing.T) {
	join := []string{"/bin/sh", "-c", `exec "$@" 2>&1`, "sh"}
	for _, tc := range []struct {
		argv, want []string
	}{
		{[]string{"go", "test", "./..."}, append(slices.Clone(join), "go", "test", "./...")},
		{[]string{"/bin/-x", "-y"}, append(slices.Clone(join), "/bin/-x", "-y")},
		{nil, nil},
		{[]string{""}, []string{""}},
		{[]string{"-x", "a"}, []string{"-x", "a"}},
	} {
		if got := JoinOutput(tc.argv); !slices.Equal(got, tc.want) {
			t.Errorf("JoinOutput(%q) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

// created is what each docker create ran: the entrypoint, then its arguments.
func created(h *hostDocker) [][]string {
	var out [][]string
	for _, c := range h.callsOf("create") {
		i := slices.Index(c.args, "--entrypoint")
		out = append(out, append([]string{c.args[i+1]}, c.args[i+3:]...))
	}
	return out
}

// shellLookups is the number of times /bin/sh was looked up.
func shellLookups(h *hostDocker) int {
	n := 0
	for _, c := range h.callsOf("cp") {
		if strings.HasSuffix(c.args[2], ":/bin/sh") {
			n++
		}
	}
	return n
}

// script writes an executable shell script named name in dir. A test that counts
// the lookups of /bin/sh runs one by its path, as a bare sh is looked up there.
func script(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestStarterExecJoinsAStreamsOutputs: Exec with a Stream, and nothing else,
// runs its command behind the shell that makes one pipe of the two outputs.
func TestStarterExecJoinsAStreamsOutputs(t *testing.T) {
	ctx := context.Background()
	h := newHostDocker(t)
	dir := resolvedTempDir(t)
	script(t, dir, "prog", "echo a; echo b >&2")
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	cmd := workspace.Command{Args: []string{"./prog", "arg"}}
	if _, err := s.Exec(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	p, err := s.Start(ctx, workspace.Command{Args: cmd.Args, Stream: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	var stream strings.Builder
	cmd.Stream = &stream
	for range 2 {
		if _, err := s.Exec(ctx, cmd); err != nil {
			t.Fatal(err)
		}
	}
	joined := append([]string{"/bin/sh", "-c", `exec "$@" 2>&1`, "sh"}, cmd.Args...)
	want := [][]string{cmd.Args, cmd.Args, joined, joined}
	if got := created(h); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("created %q, want %q", got, want)
	}
	if n := shellLookups(h); n != 1 {
		t.Errorf("/bin/sh was looked up %d times, want once", n)
	}
	if stream.String() != "a\nb\na\nb\n" {
		t.Errorf("the stream got %q", stream.String())
	}
	noTrace(t, h, lockDir)
}

// TestStarterExecInAnImageWithNoShell: the command runs as it is, both outputs
// reach the Stream, and only the first Exec makes a second container for it.
func TestStarterExecInAnImageWithNoShell(t *testing.T) {
	ctx := context.Background()
	h := newHostDocker(t)
	h.set(func(k *hostKnobs) { k.noShell = true })
	dir := resolvedTempDir(t)
	script(t, dir, "prog", "echo a; sleep 0.1; echo b >&2; exit 3")
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	var stream strings.Builder
	cmd := workspace.Command{Args: []string{"./prog"}, Stream: &stream}
	for range 2 {
		out, err := s.Exec(ctx, cmd)
		if err != nil || out.ExitCode != 3 {
			t.Fatalf("Exec = %+v, %v", out, err)
		}
	}
	got := created(h)
	if len(got) != 3 || got[0][0] != "/bin/sh" || !slices.Equal(got[1], cmd.Args) || !slices.Equal(got[2], cmd.Args) {
		t.Errorf("created %q, want the joined command once and then the command alone", got)
	}
	if n := shellLookups(h); n != 1 {
		t.Errorf("/bin/sh was looked up %d times, want once", n)
	}
	if stream.String() != "a\nb\na\nb\n" {
		t.Errorf("the stream got %q", stream.String())
	}
	noTrace(t, h, lockDir)
}

// TestStarterExecJoinsThePinnedProgram: where the program's path is pinned, and
// for a name a shell's exec would take as an option, the path is what is joined.
func TestStarterExecJoinsThePinnedProgram(t *testing.T) {
	dir := resolvedTempDir(t)
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script(t, bin, "prog", "echo ran")
	script(t, bin, "-prog", "echo ran")
	for name, tc := range map[string]struct{ prog, path string }{
		"a relative PATH entry": {"prog", "PATH=rel:" + bin},
		"a leading dash":        {"-prog", "PATH=" + bin},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostDocker(t)
			s, lockDir := openStarter(t, h, starterConfig(dir, []string{tc.path}))
			var stream strings.Builder
			out, err := s.Exec(context.Background(), workspace.Command{Args: []string{tc.prog}, Stream: &stream})
			if err != nil || out.ExitCode != 0 || stream.String() != "ran\n" {
				t.Fatalf("Exec = %+v, %v; the stream got %q", out, err, stream.String())
			}
			got := created(h)
			want := []string{"/bin/sh", "-c", `exec "$@" 2>&1`, "sh", filepath.Join(bin, tc.prog)}
			if len(got) != 2 || !slices.Equal(got[1], want) {
				t.Errorf("created %q, want last %q", got, want)
			}
			noTrace(t, h, lockDir)
		})
	}
}

// TestStarterExecFailsTheSameWithAStream: a program that is not found or cannot
// run, a name no shell hands on, and a non-zero exit give the same error kind,
// the same name of the program and the same status with a Stream as without.
func TestStarterExecFailsTheSameWithAStream(t *testing.T) {
	ctx := context.Background()
	h := newHostDocker(t)
	dir := resolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, lockDir := openStarter(t, h, starterConfig(dir, hostPath()))
	for name, tc := range map[string]struct {
		cmd    workspace.Command
		kind   error
		status int
	}{
		"a bare name not found": {cmd: workspace.Command{Args: []string{"agentworkspace-missing"}}, kind: fs.ErrNotExist},
		"a path not found":      {cmd: workspace.Command{Args: []string{"./agentworkspace-missing"}}, kind: fs.ErrNotExist},
		"not executable":        {cmd: workspace.Command{Args: []string{"./plain.txt"}}, kind: fs.ErrPermission},
		"a name with a dot":     {cmd: workspace.Command{Args: []string{"true"}, Env: []string{"a.b=1"}}},
		"a non-zero exit":       {cmd: workspace.Command{Args: []string{"sh", "-c", "exit 7"}}, status: 7},
	} {
		t.Run(name, func(t *testing.T) {
			var texts []string
			for _, stream := range []io.Writer{nil, io.Discard} {
				c := tc.cmd
				c.Stream = stream
				out, err := s.Exec(ctx, c)
				switch {
				case tc.kind != nil:
					if !errors.Is(err, tc.kind) || !strings.Contains(err.Error(), c.Args[0]) || strings.Contains(err.Error(), "/bin/sh") {
						t.Errorf("stream %v: err = %v, want %v naming %s", stream != nil, err, tc.kind, c.Args[0])
					}
				case len(c.Env) > 0:
					if err == nil || !strings.Contains(err.Error(), "a.b") {
						t.Errorf("stream %v: err = %v, want the name refused", stream != nil, err)
					}
				case err != nil || out.ExitCode != tc.status:
					t.Errorf("stream %v: Exec = %+v, %v; want status %d", stream != nil, out, err, tc.status)
				}
				if err != nil {
					texts = append(texts, err.Error())
				}
			}
			if len(texts) == 2 && texts[0] != texts[1] {
				t.Errorf("the errors differ: %q without a stream, %q with", texts[0], texts[1])
			}
		})
	}
	noTrace(t, h, lockDir)
}
