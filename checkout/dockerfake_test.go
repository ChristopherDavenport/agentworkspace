package checkout

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeContainerID is the id the fake docker gives a container it runs.
const fakeContainerID = "0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee00"

// fakeRule answers a docker command whose joined arguments contain has: what
// it prints, its exit code, and its error when it could not run.
type fakeRule struct {
	has  string
	out  string
	exit int
	err  error
}

// fakeDocker is a container.Docker that records the docker commands it is
// given and answers them by rule: the first rule whose text the joined
// arguments contain. A command no rule matches exits 0 with no output, except
// that the volumes it creates are kept, so volume ls lists them until a volume
// rm takes them away.
type fakeDocker struct {
	mu      sync.Mutex
	rules   []fakeRule
	calls   []string
	volumes []string
	// capture, when set, names the commands whose standard input the fake reads to
	// its end: each such input is kept in inputs, in the order the commands ran.
	capture string
	inputs  [][]byte
}

// newFakeDocker is a fake with the answers a local docker running a place
// gives: a root docker on Linux, no container of the name yet, a container
// that starts and runs as the sleep process, an image whose content id is
// known, and a sleep process of pid 4242 as PID 1's child.
func newFakeDocker() *fakeDocker {
	return &fakeDocker{rules: []fakeRule{
		{has: "context inspect", out: "unix:///var/run/docker.sock\n"},
		{has: "info --format", out: `{"SecurityOptions":["name=seccomp"],"OperatingSystem":"Ubuntu"}`},
		{has: "ps -a", out: ""},
		{has: "run -d --init", out: fakeContainerID + "\n"},
		{has: "inspect -f", out: "true running\n"},
		// The image sets no environment unless a test gives it one (ImageEnv).
		{has: "{{json .Config.Env}}", out: "null\n"},
		{has: "inspect --format", out: "sha256:" + strings.Repeat("a", 64) + "\n"},
		{has: "for p in /proc", out: "4242\n"},
	}}
}

// Run answers args as the rules say, and records the command.
func (f *fakeDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	joined := strings.Join(args, " ")
	var input []byte
	captured := f.capture != "" && stdin != nil && strings.Contains(joined, f.capture)
	if captured {
		input, _ = io.ReadAll(stdin)
	}
	f.mu.Lock()
	f.calls = append(f.calls, joined)
	if captured {
		f.inputs = append(f.inputs, input)
	}
	var out string
	var exit int
	var err error
	matched := false
	for _, r := range f.rules {
		if strings.Contains(joined, r.has) {
			out, exit, err, matched = r.out, r.exit, r.err, true
			break
		}
	}
	if !matched {
		switch {
		case strings.HasPrefix(joined, "volume create "):
			f.volumes = append(f.volumes, args[len(args)-1])
		case strings.HasPrefix(joined, "volume rm -f "):
			f.volumes = slices.DeleteFunc(f.volumes, func(v string) bool { return v == args[len(args)-1] })
		case strings.HasPrefix(joined, "volume ls "):
			out = strings.Join(f.volumes, "\n") + "\n"
		}
	}
	f.mu.Unlock()
	if stdout != nil {
		io.WriteString(stdout, out)
	}
	if err != nil {
		return -1, err
	}
	return exit, nil
}

// find is the calls whose joined arguments contain text, in the order given.
func (f *fakeDocker) find(text string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var got []string
	for _, c := range f.calls {
		if strings.Contains(c, text) {
			got = append(got, c)
		}
	}
	return got
}

// indexOf is the position of the first command the fake was asked for that
// contains text, in the order they ran, or -1 when none does.
func (f *fakeDocker) indexOf(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if strings.Contains(c, text) {
			return i
		}
	}
	return -1
}

// volumesLeft is the volumes the fake holds: those made and not removed.
func (f *fakeDocker) volumesLeft() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.volumes)
}

// requireCalls fails the test unless the fake was asked for text at least
// once, or not at all when want is false.
func requireCalls(t *testing.T, f *fakeDocker, text string, want bool) []string {
	t.Helper()
	got := f.find(text)
	if want && len(got) == 0 {
		t.Fatalf("no docker command contains %q; calls:\n%s", text, strings.Join(f.calls, "\n"))
	}
	if !want && len(got) > 0 {
		t.Fatalf("docker command %q was not wanted: %v", text, got)
	}
	return got
}
