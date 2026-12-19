package agentworkspace

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

// fullMade is a Made with every field set, so a round trip reads back every
// one of them.
func fullMade() Made {
	return Made{
		ID:      "a1b2c3",
		Workdir: "svc/api",
		Descriptor: Descriptor{
			Kind:     "container",
			Ref:      "sha256:0123",
			Host:     "box-host",
			Instance: "c0ffee",
			Root:     "/home/u/work",
		},
		Place: Place{
			Isolation: &Isolation{Source: SourceMade, Runtime: RuntimeRunc, User: "agent", Reach: ReachGroup},
			Network:   &Network{Source: SourceMade, Mode: NetworkAllow, Hosts: []string{"proxy.example"}},
			Files: &Files{Source: SourceMade, Mounts: []Mount{
				{Path: "/work", Access: AccessRW, Role: RoleProject},
			}},
			Secrets: &Secrets{Source: SourceMade, Names: []string{"TOKEN"}},
			Limits:  &Limits{Source: SourceMade, CPUs: 2.5, MemoryBytes: 1 << 30, PIDs: 256},
			Ecosystems: []Ecosystem{{
				Name:       "go",
				Source:     SourceMade,
				Detected:   "go.mod",
				Caches:     []Cache{{Path: "/cache/go", Access: AccessRO, Warm: true}},
				Env:        []string{"GOFLAGS"},
				Offline:    true,
				AfterFetch: "go mod verify",
			}},
			Toolchains: []Toolchain{{Source: SourceObserved, Name: "go", Version: "1.26.12"}},
			Notes:      []Note{{Source: SourceMade, Text: "offline"}},
		},
		Repos: []Repo{
			{Path: ".", Head: "abc", Branch: "main", Remote: "origin"},
			{Path: "vendor/x", Unclonable: "shallow", ReadOnly: true},
		},
		DeepDirs:   3,
		FetchHosts: map[string][]string{"go": {"proxy.golang.org"}},
		Notes:      []string{"overlay left out"},
	}
}

// fullReturned is a Returned with every field set.
func fullReturned() Returned {
	return Returned{
		Repos: []ReturnedRepo{
			{Path: ".", Branch: "workspace/a1b2c3/main", Head: "def", Commits: 2},
			{Path: "sub", Branch: "workspace/a1b2c3/HEAD-abc", Head: "fed", Err: "refused", Retryable: true, Bundle: "/state/sub.bundle", Clone: "/state/sub.clone"},
		},
		Discards: DiscardList{
			Items: []Discard{{Path: "notes.txt", Size: 12, Kind: "file"}},
			Total: 4,
			Bytes: 4096,
		},
		LostWorktrees: []string{"/tmp/wt"},
		Review:        []ReviewItem{{Path: ".husky", Reason: "hook manager config"}},
		Notes:         []string{"one repository kept"},
	}
}

// fullRequest is a MakeRequest with every field set, so a round trip reads
// back every one of them.
func fullRequest() MakeRequest {
	return MakeRequest{
		Location:   "/home/u/work",
		Workdir:    "svc/api",
		Mode:       ModeClone,
		Image:      "example.test/ecosystem:1",
		Runtime:    RuntimeRunsc,
		Limits:     MakeLimits{CPUs: 2.5, MemoryBytes: 1 << 30, PIDs: 256},
		Ecosystems: []string{"go", "npm"},
		Labels:     map[string]string{"owner": "dax"},
		From:       []ResumeFrom{{Path: "sub", Branch: "feature"}},
	}
}

func TestMakeTypesJSONRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		in   any
		out  any
	}{
		{"request", fullRequest(), new(MakeRequest)},
		{"made", fullMade(), new(Made)},
		{"returned", fullReturned(), new(Returned)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if err := json.Unmarshal(data, tc.out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got := reflect.ValueOf(tc.out).Elem().Interface()
			if !reflect.DeepEqual(got, tc.in) {
				t.Errorf("round trip changed the value:\n got  %#v\n want %#v\njson %s", got, tc.in, data)
			}
		})
	}
}

func TestMakeRequestCheck(t *testing.T) {
	base := func() MakeRequest {
		return MakeRequest{
			Location:   "/home/u/repo",
			Ecosystems: []string{"go", "npm"},
			From:       []ResumeFrom{{Path: ".", Branch: "main"}},
		}
	}
	tests := []struct {
		name        string
		edit        func(*MakeRequest)
		wantErr     bool
		unsupported bool
	}{
		{name: "valid request", edit: func(*MakeRequest) {}},
		{name: "explicit clone mode", edit: func(r *MakeRequest) { r.Mode = ModeClone }},
		{name: "resume in a subdirectory", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "sub/dir", Branch: "feature"}}
		}},
		{name: "no ecosystems and no resume", edit: func(r *MakeRequest) {
			r.Ecosystems = nil
			r.From = nil
		}},
		{name: "empty location", edit: func(r *MakeRequest) { r.Location = "" }, wantErr: true},
		{name: "relative location", edit: func(r *MakeRequest) { r.Location = "repo" }, wantErr: true},
		{name: "trailing slash", edit: func(r *MakeRequest) { r.Location = "/home/u/repo/" }, wantErr: true},
		{name: "dot dot in location", edit: func(r *MakeRequest) { r.Location = "/home/u/../u/repo" }, wantErr: true},
		{name: "unknown mode", edit: func(r *MakeRequest) { r.Mode = "copy" }, wantErr: true},
		{name: "rw mode is a known mode", edit: func(r *MakeRequest) { r.Mode = ModeRW }},
		{name: "resume path absolute", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "/etc", Branch: "main"}}
		}, wantErr: true},
		{name: "resume path escapes", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "../other", Branch: "main"}}
		}, wantErr: true},
		{name: "resume path empty", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "", Branch: "main"}}
		}, wantErr: true},
		{name: "resume names no branch", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: ".", Branch: ""}}
		}, wantErr: true},
		{name: "empty ecosystem", edit: func(r *MakeRequest) { r.Ecosystems = []string{"go", ""} }, wantErr: true},
		{name: "duplicated ecosystem", edit: func(r *MakeRequest) { r.Ecosystems = []string{"go", "go"} }, wantErr: true},
		{name: "limits set and not negative", edit: func(r *MakeRequest) {
			r.Limits = MakeLimits{CPUs: 2.5, MemoryBytes: 1 << 30, PIDs: 256}
		}},
		{name: "negative cpus", edit: func(r *MakeRequest) { r.Limits.CPUs = -1 }, wantErr: true},
		{name: "cpus not a number", edit: func(r *MakeRequest) { r.Limits.CPUs = math.NaN() }, wantErr: true},
		{name: "cpus infinite", edit: func(r *MakeRequest) { r.Limits.CPUs = math.Inf(1) }, wantErr: true},
		{name: "negative memory", edit: func(r *MakeRequest) { r.Limits.MemoryBytes = -1 }, wantErr: true},
		{name: "negative pids", edit: func(r *MakeRequest) { r.Limits.PIDs = -1 }, wantErr: true},
		{name: "runtime runc", edit: func(r *MakeRequest) { r.Runtime = RuntimeRunc }},
		{name: "runtime runsc", edit: func(r *MakeRequest) { r.Runtime = RuntimeRunsc }},
		{name: "runtime kata", edit: func(r *MakeRequest) { r.Runtime = RuntimeKata }},
		{name: "runtime none is not offered", edit: func(r *MakeRequest) { r.Runtime = RuntimeNone }, wantErr: true},
		{name: "unknown runtime", edit: func(r *MakeRequest) { r.Runtime = "docker" }, wantErr: true},
		{name: "docker name of a kata runtime", edit: func(r *MakeRequest) { r.Runtime = "io.containerd.kata.v2" }},
		{name: "docker name kata-qemu", edit: func(r *MakeRequest) { r.Runtime = "kata-qemu" }},
		{name: "docker name runsc-kvm", edit: func(r *MakeRequest) { r.Runtime = "runsc-kvm" }},
		{name: "docker name io.containerd.runc.v2", edit: func(r *MakeRequest) { r.Runtime = "io.containerd.runc.v2" }},
		{name: "runtime name with a space", edit: func(r *MakeRequest) { r.Runtime = "kata qemu" }, wantErr: true},
		{name: "runtime name with a slash", edit: func(r *MakeRequest) { r.Runtime = "kata/qemu" }, wantErr: true},
		{name: "runtime name with a newline", edit: func(r *MakeRequest) { r.Runtime = "kata\n" }, wantErr: true},
		{name: "runtime name of no family", edit: func(r *MakeRequest) { r.Runtime = "io.containerd.gvisor.v1" }, wantErr: true},
		{name: "workdir in a subdirectory", edit: func(r *MakeRequest) { r.Workdir = "svc/api" }},
		{name: "workdir the location itself", edit: func(r *MakeRequest) { r.Workdir = "." }},
		{name: "workdir absolute", edit: func(r *MakeRequest) { r.Workdir = "/etc" }, wantErr: true},
		{name: "workdir escapes", edit: func(r *MakeRequest) { r.Workdir = "../other" }, wantErr: true},
		{name: "workdir not clean", edit: func(r *MakeRequest) { r.Workdir = "svc//api" }, wantErr: true},
		{name: "workdir ends in a slash", edit: func(r *MakeRequest) { r.Workdir = "svc/" }, wantErr: true},
		{name: "resume path not clean", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "sub/../x", Branch: "main"}}
		}, wantErr: true},
		{name: "resume path with a double slash", edit: func(r *MakeRequest) {
			r.From = []ResumeFrom{{Path: "sub//x", Branch: "main"}}
		}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := base()
			tc.edit(&r)
			err := r.Check()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Check() = %v, want error %v", err, tc.wantErr)
			}
			if got := errors.Is(err, ErrModeUnsupported); got != tc.unsupported {
				t.Errorf("errors.Is(err, ErrModeUnsupported) = %v, want %v (err %v)", got, tc.unsupported, err)
			}
		})
	}
}

// TestRuntimeFamily is the table of docker runtime names and the family each
// belongs to; a name of no family, or with a character outside [A-Za-z0-9._-],
// has none.
func TestRuntimeFamily(t *testing.T) {
	tests := []struct {
		name string
		want Runtime
	}{
		{"runc", RuntimeRunc},
		{"io.containerd.runc.v2", RuntimeRunc},
		{"runsc", RuntimeRunsc},
		{"runsc-kvm", RuntimeRunsc},
		{"runsc-ptrace", RuntimeRunsc},
		{"io.containerd.runsc.v1", RuntimeRunsc},
		{"kata", RuntimeKata},
		{"kata-qemu", RuntimeKata},
		{"kata-fc", RuntimeKata},
		{"io.containerd.kata.v2", RuntimeKata},
		{"", ""},
		{"docker", ""},
		{"runcx", ""},
		{"io.containerd.gvisor.v1", ""},
		{"kata qemu", ""},
		{"kata/qemu", ""},
		{"kata\n", ""},
		{"kataé", ""},
	}
	for _, tc := range tests {
		if got := RuntimeFamily(tc.name); got != tc.want {
			t.Errorf("RuntimeFamily(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFetchRequestCheck(t *testing.T) {
	tests := []struct {
		name    string
		req     FetchRequest
		wantErr bool
	}{
		{name: "valid with packages", req: FetchRequest{Ecosystem: "go", Add: []string{"github.com/x/y@v1.2.3"}}},
		{name: "valid in the location", req: FetchRequest{Ecosystem: "npm", Dir: ".", Add: []string{"left-pad@1.3.0"}}},
		{name: "valid in a subdirectory", req: FetchRequest{Ecosystem: "uv", Dir: "svc/api"}},
		{name: "valid with no directory and no packages", req: FetchRequest{Ecosystem: "cargo"}},
		{name: "no ecosystem", req: FetchRequest{Dir: ".", Add: []string{"x"}}, wantErr: true},
		{name: "absolute directory", req: FetchRequest{Ecosystem: "go", Dir: "/etc"}, wantErr: true},
		{name: "directory escapes", req: FetchRequest{Ecosystem: "go", Dir: "../other"}, wantErr: true},
		{name: "valid directory with dots in a name", req: FetchRequest{Ecosystem: "go", Dir: "a..b/.c"}},
		{name: "directory has a dot element", req: FetchRequest{Ecosystem: "go", Dir: "./secret"}, wantErr: true},
		{name: "directory has a dot-dot element inside", req: FetchRequest{Ecosystem: "go", Dir: "x/../secret"}, wantErr: true},
		{name: "directory ends with a separator", req: FetchRequest{Ecosystem: "go", Dir: "secret/"}, wantErr: true},
		{name: "directory repeats a separator", req: FetchRequest{Ecosystem: "go", Dir: "svc//api"}, wantErr: true},
		{name: "directory holds a newline", req: FetchRequest{Ecosystem: "go", Dir: "a\nb"}, wantErr: true},
		{name: "directory holds a control character", req: FetchRequest{Ecosystem: "go", Dir: "a\x01b"}, wantErr: true},
		{name: "empty package", req: FetchRequest{Ecosystem: "go", Add: []string{""}}, wantErr: true},
		{name: "package starts with a dash", req: FetchRequest{Ecosystem: "go", Add: []string{"-modfile=/etc/x"}}, wantErr: true},
		{name: "package holds a space", req: FetchRequest{Ecosystem: "npm", Add: []string{"left pad"}}, wantErr: true},
		{name: "package holds a tab", req: FetchRequest{Ecosystem: "npm", Add: []string{"a\tb"}}, wantErr: true},
		{name: "package holds a newline", req: FetchRequest{Ecosystem: "npm", Add: []string{"a\nb"}}, wantErr: true},
		{name: "package holds a control character", req: FetchRequest{Ecosystem: "npm", Add: []string{"a\x01b"}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Check()
			if (err != nil) != tc.wantErr {
				t.Errorf("Check() = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

// planner pins the signatures of the three optional maker interfaces.
type planner struct{}

func (planner) Derive(ctx context.Context, from string, req DeriveRequest) (Made, error) {
	return Made{}, nil
}
func (planner) Run(ctx context.Context, from string, plan Plan) (RunResult, error) {
	return RunResult{}, nil
}
func (planner) Bring(ctx context.Context, into, from string) (Brought, error) {
	return Brought{}, nil
}

func TestOptionalMakerInterfaces(t *testing.T) {
	var _ Deriver = planner{}
	var _ PlanRunner = planner{}
	var _ Bringer = planner{}
}

func TestDeriveTypesRoundTrip(t *testing.T) {
	base := &Baseline{Build: [][]string{{"go", "build", "./..."}}, Dir: "svc", Env: []string{"A=b"}}
	tests := []struct {
		name string
		in   any
		out  any
	}{
		{"derive request", DeriveRequest{
			Workdir: "svc", Limits: MakeLimits{CPUs: 1.5, MemoryBytes: 1 << 20, PIDs: 10},
			Network: &PlaceNetwork{Mode: "none"}, Labels: map[string]string{"a": "b"}, Baseline: base,
		}, &DeriveRequest{}},
		{"plan", Plan{
			Baseline: base, Build: []PlanCommand{{Argv: []string{"make"}}},
			Run:     []PlanCommand{{Argv: []string{"make", "test"}, Dir: "svc", Env: map[string]string{"X": PlanOut + "/x"}}},
			Restore: []string{"go.mod"}, Remove: []string{"dir/**"},
			TimeoutSeconds: 60, MaxOutputBytes: 1 << 20,
		}, &Plan{}},
		{"run result", RunResult{
			Build:    StepResult{Ran: true, Commands: []CommandResult{{Exit: 0, Output: "/s/b-1", Bytes: 3, Overflow: true, TimedOut: true}}},
			Run:      StepResult{Ran: true, Commands: []CommandResult{{Exit: 0, Output: "/s/r-1", Bytes: 9}, {Exit: 1, Output: "/s/r-2"}}},
			Restored: []string{"a"}, Removed: []string{"b"}, Changed: []string{"c"},
			Unsplit: true, NoPin: true, Notes: []string{"n"},
		}, &RunResult{}},
		{"brought", Brought{Repos: []BroughtRepo{{Path: ".", Refs: []BroughtRef{{Name: "refs/remotes/derived/x/main", OID: "abc"}}}}}, &Brought{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, tc.out); err != nil {
				t.Fatal(err)
			}
			if got := reflect.ValueOf(tc.out).Elem().Interface(); !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("round trip: got %+v, want %+v", got, tc.in)
			}
		})
	}
	data, err := json.Marshal(Plan{Run: []PlanCommand{{Argv: []string{"go", "test"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"run":[{"argv":["go","test"]}]}` {
		t.Fatalf("zero plan marshals as %s", data)
	}
}

func TestDeriveErrors(t *testing.T) {
	errs := []error{ErrNotDerivable, ErrNoPin, ErrTooManyPlaces, ErrWider}
	for i, e := range errs {
		if !strings.HasPrefix(e.Error(), "agentworkspace:") {
			t.Errorf("%v does not start with agentworkspace:", e)
		}
		for j, f := range errs {
			if i != j && errors.Is(e, f) {
				t.Errorf("%v is %v", e, f)
			}
		}
	}
}

func TestBaselineDeriveAndPlanCheck(t *testing.T) {
	good := &Baseline{Build: [][]string{{"go", "build"}}, Dir: "svc", Env: []string{"A=b", "C="}}
	tests := []struct {
		name  string
		check func() error
		want  []string // fragments; none means sound
	}{
		{"baseline sound", func() error { return good.Check() }, nil},
		{"baseline no command", func() error { return Baseline{}.Check() }, []string{"no command"}},
		{"baseline empty command", func() error { return Baseline{Build: [][]string{{}}}.Check() }, []string{"is empty"}},
		{"baseline empty first", func() error { return Baseline{Build: [][]string{{"", "x"}}}.Check() }, []string{"is empty"}},
		{"baseline NUL", func() error { return Baseline{Build: [][]string{{"a\x00"}}}.Check() }, []string{"NUL"}},
		{"baseline dir leaves", func() error { return Baseline{Build: [][]string{{"a"}}, Dir: "../x"}.Check() }, []string{"dir"}},
		{"baseline dir abs", func() error { return Baseline{Build: [][]string{{"a"}}, Dir: "/x"}.Check() }, []string{"dir"}},
		{"baseline dir unclean", func() error { return Baseline{Build: [][]string{{"a"}}, Dir: "a/../b"}.Check() }, []string{"dir"}},
		{"baseline env no equals", func() error { return Baseline{Build: [][]string{{"a"}}, Env: []string{"A"}}.Check() }, []string{"NAME=value"}},
		{"baseline env no name", func() error { return Baseline{Build: [][]string{{"a"}}, Env: []string{"=v"}}.Check() }, []string{"NAME=value"}},
		{"baseline env NUL", func() error { return Baseline{Build: [][]string{{"a"}}, Env: []string{"A=b\x00"}}.Check() }, []string{"NAME=value"}},
		{"derive sound", func() error {
			return DeriveRequest{Workdir: "svc", Limits: MakeLimits{CPUs: 1}, Network: &PlaceNetwork{Mode: "none"}, Baseline: good}.Check()
		}, nil},
		{"derive zero", func() error { return DeriveRequest{}.Check() }, nil},
		{"derive workdir", func() error { return DeriveRequest{Workdir: "../x"}.Check() }, []string{"workdir"}},
		{"derive limits", func() error { return DeriveRequest{Limits: MakeLimits{PIDs: -1}}.Check() }, []string{"pids"}},
		{"derive network", func() error { return DeriveRequest{Network: &PlaceNetwork{Mode: "bogus"}}.Check() }, []string{""}},
		{"derive baseline", func() error { return DeriveRequest{Baseline: &Baseline{}}.Check() }, []string{"no command"}},
		{"derive several", func() error {
			return DeriveRequest{Workdir: "/x", Limits: MakeLimits{MemoryBytes: -1}, Baseline: &Baseline{}}.Check()
		}, []string{"workdir", "memory_bytes", "no command"}},
		{"plan sound", func() error {
			return Plan{Baseline: good, Build: []PlanCommand{{Argv: []string{"a"}}}, Run: []PlanCommand{{Argv: []string{"b"}, Dir: "d", Env: map[string]string{"A": PlanOut}}},
				Restore: []string{"go.mod", "**/x", "d/**"}, Remove: []string{"y"}, TimeoutSeconds: 1, MaxOutputBytes: 1}.Check()
		}, nil},
		{"plan no run", func() error { return Plan{}.Check() }, []string{"no run command"}},
		{"plan bad commands", func() error {
			return Plan{Build: []PlanCommand{{}}, Run: []PlanCommand{{Argv: []string{"a\x00"}}}}.Check()
		}, []string{"plan build command 0 has no program", "plan run command 0 holds a NUL"}},
		{"plan command dir", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}, Dir: ".."}}}.Check() }, []string{"dir"}},
		{"plan command absolute dir", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}, Dir: "/x"}}}.Check() }, []string{"dir"}},
		{"plan command unclean dir", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}, Dir: "a/../b"}}}.Check() }, []string{"dir"}},
		{"plan command env", func() error {
			return Plan{Run: []PlanCommand{{Argv: []string{"a"}, Env: map[string]string{"": "x", "A=B": "y", "C": "z\x00"}}}}.Check()
		}, []string{"environment entry"}},
		{"plan baseline", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, Baseline: &Baseline{}}.Check() }, []string{"no command"}},
		{"plan timeout", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, TimeoutSeconds: -1}.Check() }, []string{"timeout_seconds"}},
		{"plan max output", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, MaxOutputBytes: -1}.Check() }, []string{"max_output_bytes"}},
		{"plan patterns", func() error {
			return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, Restore: []string{"", "/abs", "a\x00", "a//b", "./a", "a/../b", "..", `a\b`}}.Check()
		}, []string{`""`, `"/abs"`, `"a//b"`, `"./a"`, `"a/../b"`, `".."`, `"a\\b"`}},
		{"plan remove pattern", func() error { return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, Remove: []string{"../x"}}.Check() }, []string{"remove pattern"}},
		{"plan both", func() error {
			return Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, Restore: []string{"x"}, Remove: []string{"x"}}.Check()
		}, []string{"both restored and removed"}},
		{"plan several", func() error {
			return Plan{TimeoutSeconds: -1, Restore: []string{"/a"}, Remove: []string{"/a"}}.Check()
		}, []string{"no run command", "timeout_seconds", "restore pattern", "remove pattern", "both"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check()
			if tc.want == nil {
				if err != nil {
					t.Fatalf("sound value refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("want faults, got nil")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}
