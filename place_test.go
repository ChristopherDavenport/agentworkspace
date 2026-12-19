package agentworkspace

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// rfcPlaceExample is the JSON block under the Place statement heading of
// RFC 0001, read from the document itself.
func rfcPlaceExample(t *testing.T) []byte {
	t.Helper()
	doc, err := os.ReadFile("docs/rfcs/0001-workspace-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(doc), "\n### Place statement\n")
	if !ok {
		t.Fatal("RFC 0001 has no Place statement section")
	}
	_, block, ok := strings.Cut(after, "```json\n")
	if !ok {
		t.Fatal("the Place statement section has no JSON example")
	}
	body, _, ok := strings.Cut(block, "\n```")
	if !ok {
		t.Fatal("the JSON example is not closed")
	}
	return []byte(body)
}

// placeTestdata is testdata/place.json, the RFC's example as a file.
func placeTestdata(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/place.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// decodeAny reads JSON with no type, so two documents compare by their
// content and not by the order of their members.
func decodeAny(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func decodePlace(t *testing.T, data []byte) Place {
	t.Helper()
	var p Place
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// examplePlace is the RFC's example, decoded fresh for each test.
func examplePlace(t *testing.T) Place {
	t.Helper()
	return decodePlace(t, placeTestdata(t))
}

func TestPlaceURI(t *testing.T) {
	if PlaceURI != "workspace:///place" {
		t.Errorf("PlaceURI = %q, want workspace:///place", PlaceURI)
	}
}

func TestPlaceExampleIsTheRFCsExample(t *testing.T) {
	fromRFC := decodeAny(t, rfcPlaceExample(t))
	fromFile := decodeAny(t, placeTestdata(t))
	if !reflect.DeepEqual(fromRFC, fromFile) {
		t.Errorf("testdata/place.json differs from the RFC 0001 Place statement example:\nRFC:  %v\nfile: %v", fromRFC, fromFile)
	}
}

func TestPlaceRoundTrip(t *testing.T) {
	p := examplePlace(t)
	if err := p.Validate(); err != nil {
		t.Fatalf("the RFC example does not validate: %v", err)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decodeAny(t, out), decodeAny(t, placeTestdata(t)); !reflect.DeepEqual(got, want) {
		t.Errorf("round trip changed the statement:\ngot:  %v\nwant: %v", got, want)
	}
}

func TestPlaceValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Place)
		// want is a part of the error Validate gives, or "" when the
		// statement must be valid.
		want string
	}{
		{"the example is valid", func(*Place) {}, ""},
		{"an unknown runtime", func(p *Place) { p.Isolation.Runtime = "docker" }, "runtime"},
		{"an unknown reach", func(p *Place) { p.Isolation.Reach = "pid" }, "reach"},
		{"isolation observed", func(p *Place) { p.Isolation.Source = SourceObserved }, "isolation: source"},
		{"an unknown network mode", func(p *Place) { p.Network.Mode = "bridge" }, "network: mode"},
		{"allow with no hosts", func(p *Place) { p.Network.Hosts = nil }, "names no hosts"},
		{"hosts with mode host", func(p *Place) { p.Network.Mode = NetworkHost }, "names hosts"},
		{"an empty host", func(p *Place) { p.Network.Hosts = []string{""} }, "a host is empty"},
		{"a relative mount", func(p *Place) { p.Files.Mounts[0].Path = "work" }, "absolute and clean"},
		{"a mount with ..", func(p *Place) { p.Files.Mounts[0].Path = "/work/../etc" }, "absolute and clean"},
		{"an unknown mount access", func(p *Place) { p.Files.Mounts[0].Access = "w" }, "access"},
		{"an unknown mount role", func(p *Place) { p.Files.Mounts[0].Role = "data" }, "role"},
		{"a secret that is a value", func(p *Place) { p.Secrets.Names = []string{"NPM_TOKEN=abc123"} }, "not an environment variable name"},
		{"a secret name with a dash", func(p *Place) { p.Secrets.Names = []string{"npm-token"} }, "not an environment variable name"},
		{"an empty secret name", func(p *Place) { p.Secrets.Names = []string{""} }, "not an environment variable name"},
		{"an ecosystem variable with a space", func(p *Place) { p.Ecosystems[0].Env = []string{"GO FLAGS"} }, "not an environment variable name"},
		{"secrets declared", func(p *Place) { p.Secrets.Source = SourceDeclared }, "secrets: source"},
		{"negative cpus", func(p *Place) { p.Limits.CPUs = -1 }, "cpus"},
		{"negative memory", func(p *Place) { p.Limits.MemoryBytes = -1 }, "memory_bytes"},
		{"negative pids", func(p *Place) { p.Limits.PIDs = -1 }, "pids"},
		{"limits observed", func(p *Place) { p.Limits.Source = SourceObserved }, "limits: source"},
		{"an ecosystem with no name", func(p *Place) { p.Ecosystems[0].Name = "" }, "has no name"},
		{"an ecosystem listed twice", func(p *Place) { p.Ecosystems = append(p.Ecosystems, p.Ecosystems[0]) }, "listed twice"},
		{"a made ecosystem beside a declared one of its name", func(p *Place) {
			p.Ecosystems = append(p.Ecosystems, Ecosystem{Name: "go", Source: SourceMade, Caches: []Cache{{Path: "/m", Access: AccessRO}}})
		}, ""},
		{"a toolchain listed twice", func(p *Place) { p.Toolchains = append(p.Toolchains, p.Toolchains[0]) }, "listed twice"},
		{"an ecosystem with an unknown source", func(p *Place) { p.Ecosystems[0].Source = "guess" }, "ecosystems: source"},
		{"a cache with a relative path", func(p *Place) { p.Ecosystems[0].Caches[0].Path = "pkg/mod" }, "cache path"},
		{"a cache with an unknown access", func(p *Place) { p.Ecosystems[0].Caches[0].Access = "x" }, "access"},
		{"a warm cache in a made ecosystem", func(p *Place) { p.Ecosystems[0].Source = SourceMade }, "is warm"},
		{"a toolchain that is made", func(p *Place) { p.Toolchains[0].Source = SourceMade }, "toolchains: source"},
		{"a toolchain with no version", func(p *Place) { p.Toolchains[0].Version = "" }, "needs a name and a version"},
		{"a note that is observed", func(p *Place) { p.Notes[0].Source = SourceObserved }, "notes: source"},
		{"project text valid", func(p *Place) { p.ProjectText = []ProjectText{ptx("docs/a.md", "hi\n\tthere")} }, ""},
		{"project text made", func(p *Place) { x := ptx("a.md", "x"); x.Source = SourceMade; p.ProjectText = []ProjectText{x} }, "project_text: source"},
		{"project text empty path", func(p *Place) { p.ProjectText = []ProjectText{ptx("", "x")} }, "path is empty"},
		{"project text long path", func(p *Place) { p.ProjectText = []ProjectText{ptx(strings.Repeat("a", 257), "x")} }, "over 256"},
		{"project text absolute path", func(p *Place) { p.ProjectText = []ProjectText{ptx("/a.md", "x")} }, "relative and clean"},
		{"project text unclean path", func(p *Place) { p.ProjectText = []ProjectText{ptx("a//b.md", "x")} }, "relative and clean"},
		{"project text dotdot path", func(p *Place) { p.ProjectText = []ProjectText{ptx("a/../../b", "x")} }, "relative and clean"},
		{"project text leading dotdot", func(p *Place) { p.ProjectText = []ProjectText{ptx("../b", "x")} }, ".. element"},
		{"project text control in path", func(p *Place) { p.ProjectText = []ProjectText{ptx("a\x07.md", "x")} }, "path holds"},
		{"project text empty", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "")} }, "text is empty"},
		{"project text too long", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", strings.Repeat("a", MaxProjectTextBytes+1))} }, "text is over"},
		{"project text at the bound", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", strings.Repeat("a", MaxProjectTextBytes))} }, ""},
		{"project text invalid utf-8", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "a\xffb")} }, "UTF-8"},
		{"project text escape", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "a\x1b[31m")} }, "control"},
		{"project text carriage return", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "a\r\n")} }, "control"},
		{"project text bidi embedding", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "a\u202eb")} }, "bidirectional"},
		{"project text bidi isolate", func(p *Place) { p.ProjectText = []ProjectText{ptx("a.md", "a\u2067b")} }, "bidirectional"},
		{"too many project texts", func(p *Place) { p.ProjectText = manyTexts(MaxProjectTexts+1, 1) }, "more than"},
		{"project texts total too large", func(p *Place) { p.ProjectText = manyTexts(5, MaxProjectTextBytes) }, "total over"},
		{"an empty note", func(p *Place) { p.Notes[0].Text = "" }, "has no text"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := examplePlace(t)
			tc.change(&p)
			err := p.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("Validate = %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("Validate = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func ptx(p, text string) ProjectText {
	return ProjectText{Source: SourceDeclared, Path: p, Text: text}
}

// manyTexts is n valid items of size bytes each, with distinct paths.
func manyTexts(n, size int) []ProjectText {
	var out []ProjectText
	for i := range n {
		out = append(out, ptx(fmt.Sprintf("f%d.md", i), strings.Repeat("a", size)))
	}
	return out
}

func TestPlaceMade(t *testing.T) {
	tests := []struct {
		name string
		p    Place
		want Place
	}{
		{
			name: "the example keeps its made members and notes",
			p:    examplePlace(t),
			want: func() Place {
				p := examplePlace(t)
				p.Ecosystems, p.Toolchains = nil, nil
				p.Notes = p.Notes[:1]
				return p
			}(),
		},
		{
			name: "observed and declared items go, and warm is cleared from a made cache",
			p: Place{
				Isolation: &Isolation{Source: SourceMade, Runtime: RuntimeRunc},
				Ecosystems: []Ecosystem{
					{Name: "go", Source: SourceMade, Caches: []Cache{{Path: "/m", Access: AccessRO, Warm: true}}},
					{Name: "node", Source: SourceDeclared, Detected: "package.json"},
				},
				Toolchains: []Toolchain{{Source: SourceObserved, Name: "go", Version: "1.26.12"}},
				Notes:      []Note{{Source: SourceMade, Text: "a"}, {Source: SourceDeclared, Text: "b"}},
			},
			want: Place{
				Isolation:  &Isolation{Source: SourceMade, Runtime: RuntimeRunc},
				Ecosystems: []Ecosystem{{Name: "go", Source: SourceMade, Caches: []Cache{{Path: "/m", Access: AccessRO}}}},
				Notes:      []Note{{Source: SourceMade, Text: "a"}},
			},
		},
		{
			name: "project text is never made",
			p:    Place{Notes: []Note{{Source: SourceMade, Text: "a"}}, ProjectText: []ProjectText{ptx("a.md", "x")}},
			want: Place{Notes: []Note{{Source: SourceMade, Text: "a"}}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.Made(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Made = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMergePlace(t *testing.T) {
	tests := []struct {
		name        string
		made, other Place
		want        Place
	}{
		{
			name:  "a made isolation from the place's own wire does not replace made's",
			made:  Place{Isolation: &Isolation{Source: SourceMade, Runtime: RuntimeRunsc}},
			other: Place{Isolation: &Isolation{Source: SourceMade, Runtime: RuntimeKata}},
			want:  Place{Isolation: &Isolation{Source: SourceMade, Runtime: RuntimeRunsc}},
		},
		{
			name: "observed and declared items come from other, made items from made",
			made: Place{Notes: []Note{{Source: SourceMade, Text: "a"}}},
			other: Place{
				Toolchains: []Toolchain{{Source: SourceObserved, Name: "go", Version: "1.26.12"}},
				Notes:      []Note{{Source: SourceDeclared, Text: "b"}, {Source: SourceMade, Text: "wire"}},
			},
			want: Place{
				Toolchains: []Toolchain{{Source: SourceObserved, Name: "go", Version: "1.26.12"}},
				Notes:      []Note{{Source: SourceMade, Text: "a"}, {Source: SourceDeclared, Text: "b"}},
			},
		},
		{
			name: "an observed warm cache of a made ecosystem's name stands beside it, and the made entry is not filled",
			made: Place{Ecosystems: []Ecosystem{{
				Name: "go", Source: SourceMade, Env: []string{"GOFLAGS"}, AfterFetch: "go mod download",
				Caches: []Cache{{Path: "/m", Access: AccessRO}},
			}}},
			other: Place{Ecosystems: []Ecosystem{{
				Name: "go", Source: SourceObserved, Env: []string{"GOMODCACHE"}, AfterFetch: "other",
				Caches: []Cache{{Path: "/m", Access: AccessRO, Warm: true}},
			}}},
			want: Place{Ecosystems: []Ecosystem{
				{Name: "go", Source: SourceMade, Env: []string{"GOFLAGS"}, AfterFetch: "go mod download", Caches: []Cache{{Path: "/m", Access: AccessRO}}},
				{Name: "go", Source: SourceObserved, Env: []string{"GOMODCACHE"}, AfterFetch: "other", Caches: []Cache{{Path: "/m", Access: AccessRO, Warm: true}}},
			}},
		},
		{
			name: "a declared ecosystem of a made one's name stands beside it, and the made entry is not filled",
			made: Place{Ecosystems: []Ecosystem{{Name: "go", Source: SourceMade, Caches: []Cache{{Path: "/m", Access: AccessRO}}}}},
			other: Place{Ecosystems: []Ecosystem{{
				Name: "go", Source: SourceDeclared, Detected: "go.mod", Caches: []Cache{{Path: "/m", Access: AccessRO, Warm: true}},
			}}},
			want: Place{Ecosystems: []Ecosystem{
				{Name: "go", Source: SourceMade, Caches: []Cache{{Path: "/m", Access: AccessRO}}},
				{Name: "go", Source: SourceDeclared, Detected: "go.mod", Caches: []Cache{{Path: "/m", Access: AccessRO, Warm: true}}},
			}},
		},
		{
			name: "other's invalid items are dropped, its duplicates once kept, and its made items left out",
			made: Place{Notes: []Note{{Source: SourceMade, Text: "a"}}},
			other: Place{
				Ecosystems: []Ecosystem{
					{Name: "bad", Source: SourceDeclared, Caches: []Cache{{Path: "rel", Access: AccessRO}}},
					{Name: "node", Source: SourceObserved, Detected: "package.json"},
					{Name: "node", Source: SourceObserved, Detected: "package.json"},
					{Name: "rust", Source: SourceMade},
				},
				Toolchains: []Toolchain{
					{Source: SourceObserved, Name: "go", Version: "1.26.12"},
					{Source: SourceObserved, Name: "go", Version: "1.26.12"},
					{Source: SourceObserved, Name: "", Version: "1"},
				},
				Notes: []Note{
					{Source: "trusted", Text: "x"},
					{Source: SourceDeclared, Text: "ok"},
					{Source: SourceMade, Text: "wire"},
					{Source: SourceDeclared, Text: ""},
				},
			},
			want: Place{
				Ecosystems: []Ecosystem{{Name: "node", Source: SourceObserved, Detected: "package.json"}},
				Toolchains: []Toolchain{{Source: SourceObserved, Name: "go", Version: "1.26.12"}},
				Notes:      []Note{{Source: SourceMade, Text: "a"}, {Source: SourceDeclared, Text: "ok"}},
			},
		},
		{
			name: "an ecosystem only other names is kept, and other's made one is not",
			made: Place{},
			other: Place{Ecosystems: []Ecosystem{
				{Name: "node", Source: SourceDeclared, Detected: "package.json"},
				{Name: "rust", Source: SourceMade},
			}},
			want: Place{Ecosystems: []Ecosystem{{Name: "node", Source: SourceDeclared, Detected: "package.json"}}},
		},
		{
			name:  "project text of both sides stays in order, made's first, and invalid items go",
			made:  Place{ProjectText: []ProjectText{ptx("a.md", "a")}},
			other: Place{ProjectText: []ProjectText{ptx("b.md", "b"), ptx("../c.md", "c"), {Source: SourceMade, Path: "d.md", Text: "d"}, ptx("e.md", "e")}},
			want:  Place{ProjectText: []ProjectText{ptx("a.md", "a"), ptx("b.md", "b"), ptx("e.md", "e")}},
		},
		{
			name:  "project text is trimmed from the end to the count",
			made:  Place{ProjectText: manyTexts(10, 1)},
			other: Place{ProjectText: manyTexts(10, 1)},
			want:  Place{ProjectText: append(manyTexts(10, 1), manyTexts(6, 1)...)},
		},
		{
			name:  "project text is trimmed from the end to the total",
			made:  Place{ProjectText: manyTexts(3, MaxProjectTextBytes)},
			other: Place{ProjectText: manyTexts(3, MaxProjectTextBytes)},
			want:  Place{ProjectText: append(manyTexts(3, MaxProjectTextBytes), manyTexts(1, MaxProjectTextBytes)...)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := MergePlace(tc.made, tc.other)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("MergePlace = %+v, want %+v", got, tc.want)
			}
			if err := got.Validate(); err != nil {
				t.Errorf("MergePlace does not validate: %v", err)
			}
			if !reflect.DeepEqual(got.Made(), tc.made.Made()) {
				t.Errorf("Made of the merge = %+v, want made.Made() = %+v", got.Made(), tc.made.Made())
			}
		})
	}
}

func TestPlaceUnknownMembersIgnored(t *testing.T) {
	data := []byte(`{
		"gpu": {"source": "made", "kind": "a100"},
		"isolation": {"source": "made", "runtime": "runc", "kernel": "6.6"},
		"ecosystems": [{"name": "go", "source": "made", "future": true}],
		"notes": [{"source": "made", "text": "x", "lang": "en"}],
		"project_text": [{"source": "declared", "path": "a.md", "text": "x", "lang": "en"}]
	}`)
	p := decodePlace(t, data)
	if err := p.Validate(); err != nil {
		t.Fatalf("a statement with unknown members does not validate: %v", err)
	}
	if p.Isolation == nil || p.Isolation.Runtime != RuntimeRunc || len(p.Ecosystems) != 1 || p.Ecosystems[0].Name != "go" {
		t.Fatalf("the known members were not read: %+v", p)
	}
	if len(p.ProjectText) != 1 || p.ProjectText[0].Path != "a.md" {
		t.Fatalf("project text was not read: %+v", p.ProjectText)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, unknown := range []string{"gpu", "kernel", "future", "lang"} {
		if strings.Contains(string(out), unknown) {
			t.Errorf("re-encoding kept the unknown member %q: %s", unknown, out)
		}
	}
}
