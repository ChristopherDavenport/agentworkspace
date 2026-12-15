package agentworkspace

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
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
