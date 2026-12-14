package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// The runner is a fetch.Runner.
var _ fetch.Runner = FetchRunner{}

// fetchNamed names the runner's container aw-fetch-test for the rest of the
// test, so the fake's answers can name it.
func fetchNamed(t *testing.T) {
	t.Helper()
	fetchNamedAs(t, "aw-fetch-test")
}

// fetchNamedAs names the runner's container name for the rest of the test. A
// name with fetchPrefix is one Sweep takes, as a one-shot run's.
func fetchNamedAs(t *testing.T, name string) {
	t.Helper()
	old := fetchName
	fetchName = func() (string, error) { return name, nil }
	t.Cleanup(func() { fetchName = old })
}

// fetchTemplate is the template the tests give: busybox as uid 1000, a memory
// /tmp, HOME and PATH in its environment, and a label.
func fetchTemplate() Config {
	return Config{
		Image:   "busybox:latest",
		Runtime: RuntimeRunc,
		User:    "1000:1000",
		Tmpfs:   []Tmpfs{{Path: "/tmp"}},
		Env:     []string{"HOME=/tmp", "PATH=/bin"},
		Limits:  Limits{CPUs: 1, MemoryBytes: 256 << 20, PIDs: 128},
		Labels:  map[string]string{"test": "fetch"},
	}
}

// fetchProxy is a ProxySidecar over a stand-in program: a regular file the
// sidecar's mount needs. The fake answers the sidecar's calls, so it never runs.
func fetchProxy(t *testing.T) *ProxySidecar {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agentworkspace-proxy")
	if err := os.WriteFile(bin, []byte("not run"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &ProxySidecar{Binary: bin}
}

// runArgv is the arguments of the first docker call that begins with prefix,
// or nil when there is none.
func runArgv(f *fakeDocker, prefix string) []string {
	for _, c := range f.calls {
		if strings.HasPrefix(strings.Join(c, " "), prefix) {
			return c
		}
	}
	return nil
}

// flagArg is the value docker's flag takes in args, "" when it is not there.
func flagArg(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestFetchRunnerRunsWithoutHosts(t *testing.T) {
	fastPolls(t)
	tests := []struct {
		name    string
		dir     string
		workdir string
	}{
		{name: "the input's root", dir: "", workdir: "/fetch/input"},
		{name: "a dot", dir: ".", workdir: "/fetch/input"},
		{name: "a directory under the input", dir: "src/pkg", workdir: "/fetch/input/src/pkg"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetchNamed(t)
			f := &fakeDocker{rules: startRules()}
			_, opts := testOpts(t, f)
			input, staging := t.TempDir(), t.TempDir()
			if err := os.MkdirAll(filepath.Join(input, tt.dir), 0o700); err != nil {
				t.Fatal(err)
			}
			r := FetchRunner{Config: fetchTemplate(), Options: opts}
			res, err := r.Run(context.Background(), fetch.Job{
				Commands: [][]string{{"true"}},
				Env:      []string{"CACHE={staging}/c", "PATH=/usr/bin"},
				Input:    input,
				Staging:  staging,
				Dir:      tt.dir,
			})
			if err != nil || res.Failed != "" || res.Ran != 1 {
				t.Fatalf("Run = %+v, %v; want one command run and no failure", res, err)
			}
			run := runArgv(f, "run -d --init --name aw-fetch-test ")
			if run == nil {
				t.Fatalf("no box run among %q", f.callsWith(""))
			}
			joined := strings.Join(run, " ")
			for _, want := range []string{
				"--network none",
				"--mount type=bind,src=" + input + ",dst=/fetch/input",
				"--mount type=bind,src=" + staging + ",dst=/fetch/staging",
				"-e HOME=/tmp",
				"-e PATH=/usr/bin",
				"-e CACHE=/fetch/staging/c",
				"--label test=fetch",
			} {
				if !strings.Contains(joined, want) {
					t.Errorf("box run %q lacks %q", joined, want)
				}
			}
			if strings.Contains(joined, "PATH=/bin") || strings.Contains(joined, "HTTP_PROXY") {
				t.Errorf("box run %q keeps the template's PATH or a proxy", joined)
			}
			if got := flagArg(run, "-w"); got != tt.workdir {
				t.Errorf("workdir %q, want %q", got, tt.workdir)
			}
			if got := f.callsWith("network create"); len(got) != 0 {
				t.Errorf("a no-host job made a network: %q", got)
			}
			if got := f.callsWith("run -d --init --name aw-fetch-test-proxy"); len(got) != 0 {
				t.Errorf("a no-host job made a sidecar: %q", got)
			}
			if got := f.callsWith("exec -i"); len(got) != 1 {
				t.Errorf("exec calls %q, want the command once", got)
			}
			if got := f.callsWith("rm -f -v abc123"); len(got) != 1 {
				t.Errorf("removals %q, want the container removed once", got)
			}
		})
	}
}

func TestFetchRunnerRunsWithHosts(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	f := &fakeDocker{rules: append(egressRules("aw-fetch-test-proxy"), startRules()...)}
	_, opts := testOpts(t, f)
	input, staging := t.TempDir(), t.TempDir()
	tmpl := fetchTemplate()
	tmpl.Proxy = fetchProxy(t)
	r := FetchRunner{Config: tmpl, Options: opts}
	res, err := r.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"true"}},
		Hosts:    []string{"example.com"},
		Input:    input,
		Staging:  staging,
	})
	if err != nil || res.Failed != "" || res.Ran != 1 {
		t.Fatalf("Run = %+v, %v; want one command run and no failure", res, err)
	}
	// The command runs in the box by its id, abc123; the box is the one the
	// start made. Close's three removals follow it.
	calls := sidecarCalls(f)
	if len(calls) < 3 {
		t.Fatalf("calls %q", calls)
	}
	assertCalls(t, calls[:len(calls)-3], []string{
		"version --format {{.Server.Version}}",
		iccInspect + " agentworkspace-egress",
		"network create -o com.docker.network.bridge.enable_icc=false --label",
		iccInspect + " agentworkspace-egress",
		"network create --internal",
		gatewayInspect + " aw-fetch-test-net",
		"run -d --init --name aw-fetch-test-proxy",
		"network connect aw-fetch-test-net aw-fetch-test-proxy",
		"inspect --format {{(index .NetworkSettings",
		"exec aw-fetch-test-proxy",
		"run -d --init --name aw-fetch-test --label",
		"exec -i --user 1000:1000 -w /fetch/input abc123 true",
	})
	run := strings.Join(runArgv(f, "run -d --init --name aw-fetch-test "), " ")
	for _, want := range []string{
		"--network aw-fetch-test-net",
		"-e HTTP_PROXY=http://172.18.0.5:3128",
		"--mount type=bind,src=" + input + ",dst=/fetch/input",
		"--mount type=bind,src=" + staging + ",dst=/fetch/staging",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("box run %q lacks %q", run, want)
		}
	}
	// Close ends the box, then its sidecar and network, as a container's Close does.
	assertCalls(t, calls[len(calls)-3:], []string{"rm -f -v abc123", "rm -f -v aw-fetch-test-proxy", "network rm aw-fetch-test-net"})
}

func TestFetchRunnerRefusesBeforeDocker(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	tests := []struct {
		name    string
		tmpl    func(c *Config)
		job     func(j *fetch.Job)
		wantErr string
	}{
		{name: "hosts with no proxy in the template", job: func(j *fetch.Job) { j.Hosts = []string{"example.com"} }, wantErr: "Proxy"},
		{name: "a template with mounts", tmpl: func(c *Config) { c.Mounts = []Mount{{Source: "/tmp", Target: "/x"}} }, wantErr: "Mounts"},
		{name: "a template with a name", tmpl: func(c *Config) { c.Name = "mine" }, wantErr: "Name"},
		{name: "a template with a work directory", tmpl: func(c *Config) { c.WorkDir = "/work" }, wantErr: "WorkDir"},
		{name: "a template with a network mode", tmpl: func(c *Config) { c.Network.Mode = NetworkNone }, wantErr: "network mode"},
		{name: "a template with network hosts", tmpl: func(c *Config) { c.Network.Hosts = []string{"example.com"} }, wantErr: "hosts"},
		{name: "an absolute directory", job: func(j *fetch.Job) { j.Dir = "/etc" }, wantErr: "absolute"},
		{name: "a directory leaving the input", job: func(j *fetch.Job) { j.Dir = "../x" }, wantErr: "leaves the input"},
		{name: "a directory that leaves after cleaning", job: func(j *fetch.Job) { j.Dir = "src/../../x" }, wantErr: "leaves the input"},
		{name: "a directory the input does not hold", job: func(j *fetch.Job) { j.Dir = "src/missing" }, wantErr: `"src/missing" is not under the input`},
		{name: "an input that is missing", job: func(j *fetch.Job) { j.Input = filepath.Join(j.Input, "missing") }, wantErr: "missing"},
		{name: "an empty input", job: func(j *fetch.Job) { j.Input = "" }, wantErr: "input is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: startRules()}
			_, opts := testOpts(t, f)
			tmpl := fetchTemplate()
			if tt.tmpl != nil {
				tt.tmpl(&tmpl)
			}
			job := fetch.Job{Commands: [][]string{{"true"}}, Input: t.TempDir(), Staging: t.TempDir()}
			if tt.job != nil {
				tt.job(&job)
			}
			_, err := FetchRunner{Config: tmpl, Options: opts}.Run(context.Background(), job)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Run = %v, want an error naming %q", err, tt.wantErr)
			}
			if got := f.callsWith(""); len(got) != 0 {
				t.Fatalf("a refused job made docker calls: %q", got)
			}
		})
	}
}

func TestFetchRunnerStopsAtAFailure(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	f := &fakeDocker{rules: append([]*rule{{prefix: "exec -i ", replies: []reply{
		{out: "one\n"},
		{stderr: "two\n", err: exitStatus(3)},
		{out: "never\n"},
	}}}, startRules()...)}
	_, opts := testOpts(t, f)
	r := FetchRunner{Config: fetchTemplate(), Options: opts}
	res, err := r.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"step", "one"}, {"step", "two"}, {"step", "three"}},
		Input:    t.TempDir(),
		Staging:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := fetch.Result{Ran: 1, Failed: "step two", Exit: 3, Output: "one\ntwo\n"}
	if res != want {
		t.Fatalf("Run = %+v, want %+v", res, want)
	}
	if got := f.callsWith("exec -i"); len(got) != 2 {
		t.Fatalf("exec calls %q, want the first two only", got)
	}
	if got := f.callsWith("rm -f -v abc123"); len(got) != 1 {
		t.Fatalf("removals %q, want the container removed once", got)
	}
}

func TestFetchRunnerBoundsItsOutput(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	long := strings.Repeat("x", fetch.MaxOutput)
	tests := []struct {
		name    string
		replies []reply
	}{
		{name: "a short output is kept whole", replies: []reply{{out: "a\n", stderr: "b\n"}}},
		{name: "a long output keeps its last bytes", replies: []reply{{out: "head" + long + "tail"}}},
		{name: "the bound holds across commands", replies: []reply{
			{out: strings.Repeat("x", fetch.MaxOutput-10)},
			{out: strings.Repeat("y", 20)},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: append([]*rule{{prefix: "exec -i ", replies: tt.replies}}, startRules()...)}
			_, opts := testOpts(t, f)
			var commands [][]string
			var full string
			for i, rp := range tt.replies {
				commands = append(commands, []string{"cmd", fmt.Sprint(i)})
				full += rp.out + rp.stderr
			}
			res, err := FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
				Commands: commands,
				Input:    t.TempDir(),
				Staging:  t.TempDir(),
			})
			if err != nil || res.Failed != "" || res.Ran != len(commands) {
				t.Fatalf("Run = %+v, %v; want every command run", res, err)
			}
			want := full
			if len(want) > fetch.MaxOutput {
				want = want[len(want)-fetch.MaxOutput:]
			}
			if res.Output != want {
				t.Fatalf("output is %d bytes, want the last %d of %d (ends %q)", len(res.Output), len(want), len(full), want[max(0, len(want)-8):])
			}
		})
	}
}

func TestFetchRunnerAlwaysCloses(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	tests := []struct {
		name     string
		execErr  error // the command's answer when it is not an exit status
		exitCode int   // the command's exit status when execErr is nil
		rmErr    error // docker's answer to the container's removal
		wantFail bool  // the result names the failed command
		wantErr  string
	}{
		{name: "every command ran"},
		{name: "a command failed", exitCode: 1, wantFail: true},
		{name: "docker could not run a command", execErr: errors.New("docker is gone"), wantErr: "docker is gone"},
		{name: "the removal failed after every command ran", rmErr: errors.New("device busy"), wantErr: "device busy"},
		{name: "the removal failed after a command failed", exitCode: 1, rmErr: errors.New("device busy"), wantFail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rules []*rule
			if tt.execErr != nil {
				rules = append(rules, &rule{prefix: "exec -i ", err: tt.execErr})
			} else if tt.exitCode != 0 {
				rules = append(rules, &rule{prefix: "exec -i ", err: exitStatus(tt.exitCode)})
			}
			if tt.rmErr != nil {
				rules = append(rules, &rule{prefix: "rm -f -v abc123", err: tt.rmErr})
			}
			f := &fakeDocker{rules: append(rules, startRules()...)}
			_, opts := testOpts(t, f)
			res, err := FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
				Commands: [][]string{{"step"}},
				Input:    t.TempDir(),
				Staging:  t.TempDir(),
			})
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Run = %v, want an error naming %q", err, tt.wantErr)
			}
			if tt.wantFail != (res.Failed == "step") {
				t.Fatalf("Run = %+v, want a failed command %v", res, tt.wantFail)
			}
			if got := f.callsWith("rm -f -v abc123"); len(got) != 1 {
				t.Fatalf("removals %q, want the container removed on every end", got)
			}
		})
	}
}

func TestFetchRunnerEnv(t *testing.T) {
	tests := []struct {
		name          string
		template, job []string
		want          []string
	}{
		{name: "a job's name replaces the template's, in its place", template: []string{"A=1", "B=2"}, job: []string{"B=/fetch/staging/x", "C=3"}, want: []string{"A=1", "B=/fetch/staging/x", "C=3"}},
		{name: "a name twice in the template keeps the last", template: []string{"A=1", "A=2"}, want: []string{"A=2"}},
		{name: "a name twice in the job keeps the last", job: []string{"C=1", "C=2"}, want: []string{"C=2"}},
		{name: "nothing", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fetchEnv(tt.template, tt.job); !slices.Equal(got, tt.want) {
				t.Fatalf("fetchEnv = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFetchDir(t *testing.T) {
	tests := []struct {
		dir, want string
		wantErr   bool
	}{
		{dir: "", want: "."},
		{dir: ".", want: "."},
		{dir: "src", want: "src"},
		{dir: "src/./pkg/", want: "src/pkg"},
		{dir: "a/..", want: "."},
		{dir: "/etc", wantErr: true},
		{dir: "../x", wantErr: true},
		{dir: "src/../../x", wantErr: true},
		{dir: "..", wantErr: true},
	}
	for _, tt := range tests {
		got, err := fetchDir(tt.dir)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("fetchDir(%q) = %q, %v; want %q, error %v", tt.dir, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestFetchNameIsFreshAndShaped(t *testing.T) {
	shape := regexp.MustCompile(`^agentworkspace-fetch-[0-9a-f]{12}$`)
	a, err := fetchName()
	if err != nil {
		t.Fatal(err)
	}
	b, err := fetchName()
	if err != nil {
		t.Fatal(err)
	}
	if !shape.MatchString(a) || !shape.MatchString(b) || a == b {
		t.Fatalf("fetch names %q and %q: want fresh names of the form agentworkspace-fetch-<12 hex digits>", a, b)
	}
}

// TestFetchRunnerFollowsItsLinks: an input and a staging that are links are bound
// at the directories they name, since a bind takes a resolved path.
func TestFetchRunnerFollowsItsLinks(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	f := &fakeDocker{rules: startRules()}
	_, opts := testOpts(t, f)
	realInput, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realStaging, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	input, staging := filepath.Join(base, "input"), filepath.Join(base, "staging")
	if err := os.Symlink(realInput, input); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realStaging, staging); err != nil {
		t.Fatal(err)
	}
	res, err := FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"true"}},
		Input:    input,
		Staging:  staging,
	})
	if err != nil || res.Failed != "" || res.Ran != 1 {
		t.Fatalf("Run = %+v, %v; want one command run and no failure", res, err)
	}
	run := strings.Join(runArgv(f, "run -d --init --name aw-fetch-test "), " ")
	for _, want := range []string{
		"--mount type=bind,src=" + realInput + ",dst=/fetch/input",
		"--mount type=bind,src=" + realStaging + ",dst=/fetch/staging",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("box run %q lacks %q", run, want)
		}
	}
	if strings.Contains(run, base) {
		t.Errorf("box run %q names the link's directory %s", run, base)
	}
}

// TestFetchRunnerKeepsTheLastOutput: a command that writes more than a MiB, then
// fails with an error line, leaves that line as the end of the result. The
// command's capture would have kept the start of the output and lost the line.
func TestFetchRunnerKeepsTheLastOutput(t *testing.T) {
	fastPolls(t)
	fetchNamed(t)
	f := &fakeDocker{rules: append([]*rule{{prefix: "exec -i ", replies: []reply{{
		out:    strings.Repeat("x", 2<<20),
		stderr: "error: boom\n",
		err:    exitStatus(1),
	}}}}, startRules()...)}
	_, opts := testOpts(t, f)
	res, err := FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"step"}},
		Input:    t.TempDir(),
		Staging:  t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != "step" || res.Exit != 1 {
		t.Fatalf("Run = %+v; want the step failed with exit 1", res)
	}
	if len(res.Output) != fetch.MaxOutput || !strings.HasSuffix(res.Output, "error: boom\n") {
		t.Fatalf("output is %d bytes and ends %q; want the last %d bytes, ending with the error line", len(res.Output), res.Output[max(0, len(res.Output)-20):], fetch.MaxOutput)
	}
}

func TestTail(t *testing.T) {
	tests := []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{"nothing written", 3, nil, ""},
		{"a short output is kept whole", 10, []string{"ab", "cd"}, "abcd"},
		{"the last bytes of a long output", 4, []string{"abcdef", "gh", "ij"}, "ghij"},
		{"a write longer than the limit keeps its end", 3, []string{"0123456789"}, "789"},
		{"a write past the buffer's double drops the older bytes", 2, []string{"ab", "cd", "e"}, "de"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tl := newTail(tt.limit)
			for _, w := range tt.writes {
				if n, err := tl.Write([]byte(w)); n != len(w) || err != nil {
					t.Fatalf("Write(%q) = %d, %v", w, n, err)
				}
			}
			if got := tl.text(); got != tt.want {
				t.Fatalf("text = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFetchRunnerRemovesItsLockFile: a fetch whose container is removed leaves no
// lock file behind, as a one-shot run does not.
func TestFetchRunnerRemovesItsLockFile(t *testing.T) {
	fastPolls(t)
	fetchNamedAs(t, fetchPrefix+"clean")
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	res, err := FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"true"}},
		Input:    t.TempDir(),
		Staging:  t.TempDir(),
	})
	if err != nil || res.Ran != 1 {
		t.Fatalf("Run = %+v, %v; want one command run", res, err)
	}
	if names := lockFiles(t, dir); len(names) != 0 {
		t.Fatalf("lock files left after a clean fetch: %v", names)
	}
}

// TestFetchRunnerKeepsALockAfterAFailedClose: when the container's removal fails,
// the fetch returns its error, releases the lock and keeps the lock file, so a
// Sweep in the same process takes the container and its file, as a one-shot run's.
func TestFetchRunnerKeepsALockAfterAFailedClose(t *testing.T) {
	fastPolls(t)
	name := fetchPrefix + "stuck"
	fetchNamedAs(t, name)
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	owner, err := ownerOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.rules = append([]*rule{
		// New's look finds no container; the sweep's look finds the one left.
		{prefix: "ps -a --no-trunc --filter name=", replies: []reply{{}, {out: name + "\tabc123\trunning\t1\t" + owner + "\n"}}},
		// The fetch's removal fails once; the sweep's succeeds.
		{prefix: "rm -f -v abc123", replies: []reply{{err: errors.New("device busy")}, {}}},
		{prefix: "ps -a --no-trunc --filter label=", outs: []string{"abc123\n"}},
		{prefix: "inspect --type container", outs: []string{"/" + name + "\tabc123\tfalse\t" + mustJSON(t, map[string]string{"test": "fetch", OwnerLabel: owner}) + "\n"}},
	}, startRules()...)
	_, err = FetchRunner{Config: fetchTemplate(), Options: opts}.Run(context.Background(), fetch.Job{
		Commands: [][]string{{"true"}},
		Input:    t.TempDir(),
		Staging:  t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "device busy") {
		t.Fatalf("Run = %v, want the removal's error", err)
	}
	if !lockFree(t, dir, name) {
		t.Fatal("the failed fetch kept its lock")
	}
	if _, err := os.Stat(lockPath(dir, name)); err != nil {
		t.Fatalf("the failed fetch removed its lock file: %v", err)
	}
	removed, err := Sweep(context.Background(), map[string]string{"test": "fetch"}, nil, opts...)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !slices.Equal(removed, []string{name}) {
		t.Fatalf("Sweep removed %q, want the fetch's container", removed)
	}
	if names := lockFiles(t, dir); len(names) != 0 {
		t.Fatalf("lock files left after the sweep: %v", names)
	}
}
