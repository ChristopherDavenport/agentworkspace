package fetch_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// project writes files (slash-separated names) under a new directory and returns
// it with an os.Root on it, which is what Prepare takes.
func project(t *testing.T, files map[string]string) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

// head serves the given content as HEAD's, and nothing else.
func head(files map[string]string) fetch.Head {
	return func(rel string) ([]byte, bool, error) {
		c, ok := files[rel]
		return []byte(c), ok, nil
	}
}

// work is a new empty directory for a preparation.
func work(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "work")
}

// mkWork makes a work directory, which Prepare requires to exist.
func mkWork(t *testing.T) string {
	t.Helper()
	w := work(t)
	if err := os.Mkdir(w, 0o700); err != nil {
		t.Fatal(err)
	}
	return w
}

// goRequest is a request whose start is go.mod and go.sum, with go.sum brought back
// whole.
func goRequest() fetch.Request {
	return fetch.Request{
		Commands: [][]string{{"go", "mod", "download"}},
		Env:      map[string]string{"GOMODCACHE": "{staging}/mod"},
		Hosts:    []string{"proxy.golang.org"},
		Start:    []string{"go.mod", "go.sum"},
		Caches:   []string{"mod"},
		Back:     fetch.Back{Whole: []string{"go.sum"}},
	}
}

// runner runs f in place of the commands and reports one ran per command.
func runner(f func(job fetch.Job) error) fetch.Runner {
	return fetch.RunnerFunc(func(_ context.Context, job fetch.Job) (fetch.Result, error) {
		if err := f(job); err != nil {
			return fetch.Result{}, err
		}
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
}

// writeInput writes content to name in the job's input.
func writeInput(job fetch.Job, name, content string) error {
	return os.WriteFile(filepath.Join(job.Input, filepath.FromSlash(name)), []byte(content), 0o600)
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckRefusesMalformedRequests(t *testing.T) {
	tests := []struct {
		name string
		edit func(*fetch.Request)
	}{
		{"no commands", func(r *fetch.Request) { r.Commands = nil }},
		{"empty program", func(r *fetch.Request) { r.Commands = [][]string{{""}} }},
		{"no hosts", func(r *fetch.Request) { r.Hosts = nil }},
		{"host with a wildcard", func(r *fetch.Request) { r.Hosts = []string{"*.golang.org"} }},
		{"host an IP address", func(r *fetch.Request) { r.Hosts = []string{"10.0.0.1"} }},
		{"host port zero", func(r *fetch.Request) { r.Hosts = []string{"proxy.golang.org:0"} }},
		{"env with a brace", func(r *fetch.Request) { r.Env = map[string]string{"X": "{home}/x"} }},
		{"env name not a name", func(r *fetch.Request) { r.Env = map[string]string{"A=B": "x"} }},
		{"start escapes the project", func(r *fetch.Request) { r.Start = []string{"../go.mod"} }},
		{"start absolute", func(r *fetch.Request) { r.Start = []string{"/etc/go.mod"} }},
		{"start wildcard", func(r *fetch.Request) { r.Start = []string{"*.mod"} }},
		{"no start", func(r *fetch.Request) { r.Start = nil }},
		{"dir escapes", func(r *fetch.Request) { r.Dir = "../x" }},
		{"stub not a glob under **", func(r *fetch.Request) { r.Stubs = []string{"*.rs"} }},
		{"cache name with a slash", func(r *fetch.Request) { r.Caches = []string{"a/b"} }},
		{"cache named twice", func(r *fetch.Request) { r.Caches = []string{"mod", "mod"} }},
		{"back escapes", func(r *fetch.Request) { r.Back.Whole = []string{"../go.sum"} }},
		{"json member empty", func(r *fetch.Request) {
			r.Back.JSONFields = map[string][]string{"go.sum": {""}}
		}},
		{"refuse contains an empty string", func(r *fetch.Request) {
			r.Refuse.Contains = map[string][]string{"go.sum": {""}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := goRequest()
			tt.edit(&r)
			if err := r.Check(); err == nil {
				t.Fatal("Check accepted the request; want an error")
			}
		})
	}
	if err := goRequest().Check(); err != nil {
		t.Fatalf("the base request: %v", err)
	}
}

func TestPrepareDiffsEachCopyAgainstHead(t *testing.T) {
	_, fsys := project(t, map[string]string{
		"go.mod": "module x\n",
		"go.sum": "a\nb\n",
	})
	p, err := fetch.Prepare(fsys, goRequest(), head(map[string]string{
		"go.mod": "module x\n",
		"go.sum": "a\nc\n",
	}), mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Diffs) != 2 {
		t.Fatalf("diffs = %d, want 2", len(p.Diffs))
	}
	if d := p.Diffs[0]; d.Path != "go.mod" || d.Changed != 0 || d.Text != "" {
		t.Errorf("go.mod diff = %+v, want unchanged", d)
	}
	if d := p.Diffs[1]; d.Path != "go.sum" || d.Changed != 2 || d.Text != "@@ -1,2 +1,2 @@\n a\n-c\n+b\n" {
		t.Errorf("go.sum diff = %+v, want -c and +b", d)
	}
	if _, ok := p.Files["go.sum"]; !ok {
		t.Error("go.sum is not among the copied files")
	}
}

func TestPrepareCopiesStartFilesAndStubsOnly(t *testing.T) {
	_, fsys := project(t, map[string]string{
		"go.mod":        "module x\n",
		"go.sum":        "",
		"src/lib.rs":    "fn main() {}\n",
		"src/other.txt": "not copied\n",
		".git/config":   "x\n",
	})
	req := goRequest()
	req.Stubs = []string{"**/*.rs"}
	p, err := fetch.Prepare(fsys, req, nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Stubs, []string{"src/lib.rs"}) {
		t.Errorf("stubs = %v, want [src/lib.rs]", p.Stubs)
	}
	if b, err := os.ReadFile(filepath.Join(p.Input, "src", "lib.rs")); err != nil || len(b) != 0 {
		t.Errorf("stub = %q, %v; want an empty file", b, err)
	}
	if _, err := os.Stat(filepath.Join(p.Input, "src", "other.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file no pattern names was copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.Staging, "mod")); err != nil {
		t.Errorf("the cache directory is missing: %v", err)
	}
}

// A refusing string is found however a JSON or YAML string can spell it, and a
// file that only has backslashes, anchors or escapes of its own passes.
func TestPrepareRefusesASpelledString(t *testing.T) {
	const yaml, json = "pnpm-workspace.yaml", "package.json"
	for _, tt := range []struct {
		name, file, content string
		refused             bool
	}{
		{"as it stands", yaml, "configDependencies: {a: 1.0.0}\n", true},
		{"a value by its anchor", yaml, "x: &k configDependencies\n*k : {a: 1.0.0}\n", true},
		{"yaml \\u", yaml, `"config\u0044ependencies": {a: 1.0.0}`, true},
		{"yaml \\x", yaml, `"\x63onfig\x44ependencies": {a: 1.0.0}`, true},
		{"yaml \\U", yaml, `"config\U00000044ependencies": {a: 1.0.0}`, true},
		{"yaml every letter", yaml, `"\x63\x6f\x6e\x66\x69\x67\u0044\u0065\u0070\u0065\u006e\u0064\u0065\u006e\u0063\u0069\u0065\u0073": {a: 1.0.0}`, true},
		{"yaml joined lines", yaml, "? \"config\\\n  Dependencies\"\n: {a: 1.0.0}\n", true},
		{"yaml joined lines, CRLF", yaml, "? \"config\\\r\n\r\n\tDependencies\"\n: {a: 1.0.0}\n", true},
		{"yaml after an escaped quote", yaml, `{"\"": 1, "config\u0044ependencies": {a: 1.0.0}}`, true},
		{"json \\u", json, `{"pnpm": {"config\u0044ependencies": {"a": "1.0.0"}}}`, true},

		{"yaml, ordinary", yaml, "packages:\n  - 'packages/*'\n  - \"!**/test/**\"\n  - 'win\\apps\\*'\ncatalog: &c\n  react: ^19\ncatalogs: {next: *c}\n", false},
		{"yaml, escapes of its own", yaml, `description: "caf\u00e9 \x41 \U0001F600 \t \u12"`, false},
		{"json, ordinary", json, `{"name": "x", "description": "caf\u00e9 \ud83d\ude00", "scripts": {"t": "a \\\"b\\\" C:\\\\users"}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, root := project(t, map[string]string{tt.file: tt.content})
			req := goRequest()
			req.Start = []string{tt.file}
			req.Back = fetch.Back{Whole: []string{tt.file}}
			req.Refuse.Contains = map[string][]string{tt.file: {"pnpmfile", "configDependencies"}}
			_, err := fetch.Prepare(root, req, nil, mkWork(t), fetch.Options{})
			if tt.refused && (err == nil || !strings.Contains(err.Error(), "configDependencies")) {
				t.Errorf("Prepare: %v; want a refusal that names the string", err)
			}
			if !tt.refused && err != nil {
				t.Errorf("Prepare refused it: %v", err)
			}
		})
	}
}

func TestPrepareRefusals(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		link  bool // go.sum is a link to go.mod
		opt   fetch.Options
		req   func(*fetch.Request)
	}{
		{
			name:  "start file is a link",
			files: map[string]string{"go.mod": "module x\n"},
			link:  true,
		},
		{
			name:  "host not allowed",
			files: map[string]string{"go.mod": "module x\n", "go.sum": ""},
			opt:   fetch.Options{Hosts: []string{"proxy.golang.org"}},
			req:   func(r *fetch.Request) { r.Hosts = []string{"evil.example.com"} },
		},
		{
			name:  "file over the size cap",
			files: map[string]string{"go.mod": "module x\n", "go.sum": strings.Repeat("x", 40)},
			opt:   fetch.Options{MaxFile: 16},
		},
		{
			name:  "too many files",
			files: map[string]string{"go.mod": "module x\n", "sub/go.mod": "module y\n", "go.sum": ""},
			opt:   fetch.Options{MaxFiles: 1},
			req:   func(r *fetch.Request) { r.Start = []string{"**/go.mod", "go.sum"} },
		},
		{
			name:  "a present file refuses",
			files: map[string]string{"go.mod": "module x\n", "go.sum": "", "sub/.pnpmfile.cjs": ""},
			req: func(r *fetch.Request) {
				r.Start = []string{"go.mod", "go.sum", "**/.pnpmfile.cjs"}
				r.Refuse.Exists = []string{"**/.pnpmfile.cjs"}
			},
		},
		{
			name:  "a copied file holds a refusing string",
			files: map[string]string{"go.mod": "module x\n", "go.sum": "pnpmfile here\n"},
			req: func(r *fetch.Request) {
				r.Refuse.Contains = map[string][]string{"go.sum": {"pnpmfile"}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, root := project(t, tt.files)
			if tt.link {
				// go.sum, a start pattern, is a link the walk must refuse.
				if err := os.Symlink(filepath.Join(dir, "go.mod"), filepath.Join(dir, "go.sum")); err != nil {
					t.Fatal(err)
				}
			}
			req := goRequest()
			if tt.req != nil {
				tt.req(&req)
			}
			if _, err := fetch.Prepare(root, req, nil, mkWork(t), tt.opt); err == nil {
				t.Fatal("Prepare accepted it; want a refusal")
			}
		})
	}
}

func TestFetchRefusesAChangeTheBackSectionDoesNotName(t *testing.T) {
	dir, fsys := project(t, map[string]string{
		"go.mod":       "module x\n",
		"go.sum":       "old\n",
		"package.json": "{\n  \"name\": \"x\",\n  \"dependencies\": {\"a\": \"1\"}\n}\n",
	})
	req := goRequest()
	req.Start = []string{"go.mod", "go.sum", "package.json"}
	req.Back.JSONFields = map[string][]string{"package.json": {"dependencies"}}
	p, err := fetch.Prepare(fsys, req, nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := runner(func(job fetch.Job) error {
		if err := writeInput(job, "go.sum", "new\n"); err != nil {
			return err
		}
		if err := writeInput(job, "package.json", "{\"name\": \"y\", \"dependencies\": {\"a\": \"2\", \"b\": \"3\"}}"); err != nil {
			return err
		}
		// A file the request does not name changes too: it must not come back.
		if err := writeInput(job, "go.mod", "module changed\n"); err != nil {
			return err
		}
		// A stub-free new lockfile, named by no Back pattern, stays in the input.
		return writeInput(job, "extra.txt", "x")
	})
	out, err := fetch.Fetch(context.Background(), p, run, dir)
	if err == nil {
		// go.mod changed in the input without a Back pattern naming it: refused.
		t.Fatalf("Fetch accepted a change the Back section does not name; brought %v", out.Brought)
	}
	if got := readFile(t, dir, "go.sum"); got != "old\n" {
		t.Errorf("go.sum = %q after a refused bring-back; want it unchanged", got)
	}
}

func TestFetchMergesNamedJSONMembersAndWholeFiles(t *testing.T) {
	dir, fsys := project(t, map[string]string{
		"go.mod":       "module x\n",
		"go.sum":       "old\n",
		"package.json": "{\n  \"name\": \"x\",\n  \"dependencies\": {\"a\": \"1\"}\n}\n",
	})
	req := goRequest()
	req.Start = []string{"go.mod", "go.sum", "package.json"}
	req.Back.JSONFields = map[string][]string{"package.json": {"dependencies"}}
	p, err := fetch.Prepare(fsys, req, nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := runner(func(job fetch.Job) error {
		if err := writeInput(job, "go.sum", "new\n"); err != nil {
			return err
		}
		return writeInput(job, "package.json", "{\"name\": \"y\", \"dependencies\": {\"a\": \"2\", \"b\": \"3\"}}")
	})
	out, err := fetch.Fetch(context.Background(), p, run, dir)
	if err != nil {
		t.Fatal(err)
	}
	// Data is what each write put in the project: the fetch's copy, and the
	// merged object that landed.
	want := []fetch.Brought{
		{Path: "go.sum", How: "whole", Data: []byte("new\n")},
		{Path: "package.json", How: "fields dependencies", Data: []byte(readFile(t, dir, "package.json"))},
	}
	if !reflect.DeepEqual(out.Brought, want) {
		t.Fatalf("brought = %+v, want %+v", out.Brought, want)
	}
	if got := readFile(t, dir, "go.sum"); got != "new\n" {
		t.Errorf("go.sum = %q, want the fetch's copy", got)
	}
	var pkg struct {
		Name string
		Deps map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(readFile(t, dir, "package.json")), &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.Name != "x" || !reflect.DeepEqual(pkg.Deps, map[string]string{"a": "2", "b": "3"}) {
		t.Errorf("package.json = %+v; want the project's name and the fetch's dependencies", pkg)
	}
}

func TestFetchAllOrNothing(t *testing.T) {
	dir, fsys := project(t, map[string]string{
		"go.mod":       "module x\n",
		"go.sum":       "old\n",
		"package.json": "{\"dependencies\": {\"a\": \"1\"}}\n",
	})
	req := goRequest()
	req.Start = []string{"go.mod", "go.sum", "package.json"}
	req.Back.JSONFields = map[string][]string{"package.json": {"dependencies"}}
	p, err := fetch.Prepare(fsys, req, nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := runner(func(job fetch.Job) error {
		if err := writeInput(job, "go.sum", "new\n"); err != nil {
			return err
		}
		return writeInput(job, "package.json", "{\"dependencies\": {\"a\": \"2\"}}")
	})
	// The project's package.json changes after the preparation: the bring-back
	// refuses, and the go.sum that could have come back must not.
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{\"dependencies\": {\"z\": \"9\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.Fetch(context.Background(), p, run, dir); err == nil {
		t.Fatal("Fetch accepted a project file that changed since the preparation")
	}
	if got := readFile(t, dir, "go.sum"); got != "old\n" {
		t.Errorf("go.sum = %q; the refused bring-back must write nothing", got)
	}
	if got := readFile(t, dir, "package.json"); got != "{\"dependencies\": {\"z\": \"9\"}}\n" {
		t.Errorf("package.json = %q; want the project's own change kept", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "fetch") {
			t.Errorf("a staged file %q was left behind", e.Name())
		}
	}
}

func TestBringBackRefusesLinksSizeAndDeletion(t *testing.T) {
	tests := []struct {
		name string
		opt  fetch.Options
		run  func(job fetch.Job) error
	}{
		{
			name: "a link replaces the copy",
			run: func(job fetch.Job) error {
				if err := os.Remove(filepath.Join(job.Input, "go.sum")); err != nil {
					return err
				}
				return os.Symlink("/etc/hostname", filepath.Join(job.Input, "go.sum"))
			},
		},
		{
			name: "the copy grows past the cap",
			opt:  fetch.Options{MaxFile: 16},
			run: func(job fetch.Job) error {
				return writeInput(job, "go.sum", strings.Repeat("y", 200))
			},
		},
		{
			name: "the copy is deleted",
			run: func(job fetch.Job) error {
				return os.Remove(filepath.Join(job.Input, "go.sum"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": "old\n"})
			p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), tt.opt)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fetch.Fetch(context.Background(), p, runner(tt.run), dir); err == nil {
				t.Fatal("Fetch brought back a file it must refuse")
			}
			if got := readFile(t, dir, "go.sum"); got != "old\n" {
				t.Errorf("go.sum = %q; a refused bring-back must write nothing", got)
			}
		})
	}
}

func TestFetchFailedOrCancelledBringsNothingBack(t *testing.T) {
	dir, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": "old\n"})
	p, err := fetch.Prepare(fsys, goRequest(), nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	failing := fetch.RunnerFunc(func(_ context.Context, job fetch.Job) (fetch.Result, error) {
		if err := writeInput(job, "go.sum", "new\n"); err != nil {
			return fetch.Result{}, err
		}
		return fetch.Result{Failed: "go mod download", Exit: 1, Output: "no route"}, nil
	})
	out, err := fetch.Fetch(context.Background(), p, failing, dir)
	if err != nil {
		t.Fatalf("a failed command is a result, not an error: %v", err)
	}
	if out.Run.Failed == "" || len(out.Brought) != 0 {
		t.Errorf("outcome = %+v; want a failure and nothing brought back", out)
	}
	if got := readFile(t, dir, "go.sum"); got != "old\n" {
		t.Errorf("go.sum = %q after a failed fetch", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok := runner(func(job fetch.Job) error { return writeInput(job, "go.sum", "new\n") })
	if _, err := fetch.Fetch(ctx, p, ok, dir); err == nil {
		t.Fatal("a cancelled fetch brought back")
	}
	if got := readFile(t, dir, "go.sum"); got != "old\n" {
		t.Errorf("go.sum = %q after a cancelled fetch", got)
	}
}

func TestExpandStaging(t *testing.T) {
	got := fetch.ExpandStaging([]string{"GOMODCACHE={staging}/mod", "GOFLAGS=-x"}, "/place/staging")
	want := []string{"GOMODCACHE=/place/staging/mod", "GOFLAGS=-x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ExpandStaging = %q, want %q", got, want)
	}
}

func TestRunnerSeesTheRequestAndNoProject(t *testing.T) {
	dir, fsys := project(t, map[string]string{"go.mod": "module x\n", "go.sum": "", "secret.env": "TOKEN=1\n", "sub/keep": ""})
	req := goRequest()
	req.Dir = "sub"
	req.Start = []string{"go.mod", "go.sum"}
	req.Env = map[string]string{"GOMODCACHE": "{staging}/mod", "GOPROXY": "https://proxy.golang.org"}
	p, err := fetch.Prepare(fsys, req, nil, mkWork(t), fetch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var got fetch.Job
	run := runner(func(job fetch.Job) error {
		got = job
		return nil
	})
	if _, err := fetch.Fetch(context.Background(), p, run, dir); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Env, []string{"GOMODCACHE={staging}/mod", "GOPROXY=https://proxy.golang.org"}) {
		t.Errorf("env = %q", got.Env)
	}
	if got.Dir != "sub" || !reflect.DeepEqual(got.Hosts, []string{"proxy.golang.org"}) || !reflect.DeepEqual(got.Caches, []string{"mod"}) {
		t.Errorf("job = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(got.Input, "secret.env")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file the request does not start from reached the input: %v", err)
	}
}
