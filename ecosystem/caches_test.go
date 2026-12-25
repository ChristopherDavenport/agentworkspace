package ecosystem_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// cacheWith is a shared cache named tool, with the host directory dir.
func cacheWith(dir ecosystem.CacheDir) ecosystem.Cache {
	return ecosystem.Cache{Name: "tool", Access: ecosystem.Shared, Dir: dir}
}

// fixed is a seam whose command prints out, whatever it is given.
func fixed(out string) func(context.Context, string, []string, []string) ([]byte, error) {
	return func(context.Context, string, []string, []string) ([]byte, error) {
		return []byte(out), nil
	}
}

// script writes a shell script named name under dir, which is made, and returns
// its path. The body is the script's lines after the #!/bin/sh line.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// skipWithoutShell skips the tests that run a real script, on a system with no
// POSIX shell.
func skipWithoutShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the scripts are POSIX shell")
	}
}

// TestResolveCacheDirLiteral holds a literal host directory to its rule: it is
// returned cleaned, it is absolute and holds no {home}, and it is not a
// credential or a whole home.
func TestResolveCacheDirLiteral(t *testing.T) {
	base := t.TempDir()
	tests := []struct {
		name    string
		dir     string
		want    string
		missing bool
		refused bool
		wantErr bool
	}{
		{"a missing dir with a trailing slash", base + "/x/", base + "/x", true, false, false},
		{"dot and dotdot are cleaned", base + "/a/./../b", base + "/b", true, false, false},
		{"an existing dir", base, base, false, false, false},
		{"a relative path", "cache/x", "", false, false, true},
		{"home in the path", "{home}/x", "", false, false, true},
		{"a credential name", "/home/chris/.ssh", "", false, true, false},
		{"a whole home", "/home/chris", "", false, true, false},
		{"the root", "/", "", false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loc, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Path: tt.dir}), ecosystem.ResolveOptions{})
			switch {
			case tt.refused:
				if !errors.Is(err, ecosystem.ErrCacheRefused) {
					t.Fatalf("error = %v, want ErrCacheRefused", err)
				}
			case tt.wantErr:
				if err == nil {
					t.Fatalf("got %+v, want an error", loc)
				}
			default:
				if err != nil {
					t.Fatalf("error = %v", err)
				}
				if loc.Path != tt.want || loc.Missing != tt.missing {
					t.Errorf("got %+v, want path %q missing %v", loc, tt.want, tt.missing)
				}
			}
		})
	}
}

// TestResolveCacheDirCommandOutput holds what a cache's command prints to the
// rule: exactly one absolute line, a directory or a missing one, not a credential
// or a whole home. The seam stands for the command, so no process runs.
func TestResolveCacheDirCommandOutput(t *testing.T) {
	base := t.TempDir()
	big := "/" + strings.Repeat("a", 5000) + "\n"
	tests := []struct {
		name    string
		out     string
		want    string
		missing bool
		err     error
	}{
		{"one line", "BASE/cache\n", "BASE/cache", true, nil},
		{"no newline", "BASE/cache", "BASE/cache", true, nil},
		{"empty", "", "", false, ecosystem.ErrCacheCommand},
		{"only a newline", "\n", "", false, ecosystem.ErrCacheCommand},
		{"two lines", "BASE/a\nBASE/b\n", "", false, ecosystem.ErrCacheCommand},
		{"a carriage return", "BASE/a\r\n", "", false, ecosystem.ErrCacheCommand},
		{"a relative path", "cache\n", "", false, ecosystem.ErrCacheCommand},
		{"more than the output limit", big, "", false, ecosystem.ErrCacheCommand},
		{"a whole home", "/home/chris\n", "", false, ecosystem.ErrCacheRefused},
		{"a credential directory", "/home/chris/.cargo\n", "", false, ecosystem.ErrCacheRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := strings.ReplaceAll(tt.out, "BASE", base)
			opts := ecosystem.ResolveOptions{Run: fixed(out)}
			loc, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{"tool", "dir"}}), opts)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("error = %v, want %v", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			if want := strings.ReplaceAll(tt.want, "BASE", base); loc.Path != want || loc.Missing != tt.missing {
				t.Errorf("got %+v, want path %q missing %v", loc, want, tt.missing)
			}
		})
	}
}

// TestResolveCacheDirSymlinkIsResolved holds a command's directory that exists to
// its resolved path: the link is not what the place mounts.
func TestResolveCacheDirSymlinkIsResolved(t *testing.T) {
	skipWithoutShell(t)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	loc, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{"tool"}}), ecosystem.ResolveOptions{Run: fixed(link + "\n")})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != want || loc.Missing {
		t.Errorf("got %+v, want the resolved %q, present", loc, want)
	}
}

// TestResolveCacheDirOwnDirectoryRefused holds a command that prints the directory
// it ran in: that directory is removed after the run, so it is not a cache.
func TestResolveCacheDirOwnDirectoryRefused(t *testing.T) {
	run := func(_ context.Context, dir string, _, _ []string) ([]byte, error) {
		return []byte(dir + "\n"), nil
	}
	_, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{"tool"}}), ecosystem.ResolveOptions{Run: run})
	if !errors.Is(err, ecosystem.ErrCacheCommand) {
		t.Fatalf("error = %v, want ErrCacheCommand", err)
	}
}

// TestResolveCacheDirCommandFailure holds a command that fails, which the
// resolver reports as ErrCacheCommand and keeps the cause of.
func TestResolveCacheDirCommandFailure(t *testing.T) {
	boom := errors.New("boom")
	run := func(context.Context, string, []string, []string) ([]byte, error) { return nil, boom }
	_, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{"tool"}}), ecosystem.ResolveOptions{Run: run})
	if !errors.Is(err, ecosystem.ErrCacheCommand) || !errors.Is(err, boom) {
		t.Fatalf("error = %v, want ErrCacheCommand and the command's error", err)
	}
}

// offlineDirEnv is what a cache of the tests sets for its command.
func offlineDirEnv() map[string]string {
	return map[string]string{
		"GOTOOLCHAIN": "local", "GOWORK": "off", "GOFLAGS": "", "COREPACK_ENABLE_PROJECT_SPEC": "0",
		"COREPACK_ENABLE_NETWORK": "0", "COREPACK_ENABLE_DOWNLOAD_PROMPT": "0", "npm_config_offline": "true",
	}
}

// TestResolveCacheDirEnvironment holds the environment and working directory a
// command runs in to the rule: a fresh empty directory that is not the caller's,
// and only the variables the resolver gives, with the PATH's forbidden and
// relative entries dropped.
func TestResolveCacheDirEnvironment(t *testing.T) {
	t.Setenv("ECOSYSTEM_TEST_LEAK", "host")
	project := t.TempDir()
	var gotDir string
	var gotEnv, gotArgv []string
	run := func(_ context.Context, dir string, env, argv []string) ([]byte, error) {
		gotDir, gotEnv, gotArgv = dir, env, argv
		fi, err := os.ReadDir(dir)
		if err != nil || len(fi) != 0 {
			t.Errorf("the command's directory %q: %v, entries %d; want empty", dir, err, len(fi))
		}
		return []byte(project + "/out\n"), nil
	}
	opts := ecosystem.ResolveOptions{
		Home:      "/home/box",
		Path:      "/bin/a::rel/dir:" + project + "/bin:/usr/bin",
		Forbidden: []string{project},
		Run:       run,
	}
	c := cacheWith(ecosystem.CacheDir{Command: []string{"tool", "dir"}})
	c.DirEnv = offlineDirEnv()
	if _, err := ecosystem.ResolveCacheDir(context.Background(), c, opts); err != nil {
		// The printed directory is in the project, which is forbidden to the place
		// but not to the resolver; it is missing, so it resolves.
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if gotDir == cwd || strings.HasPrefix(gotDir, cwd+string(filepath.Separator)) {
		t.Errorf("the command ran in %q, the caller's directory", gotDir)
	}
	if !slices.Equal(gotArgv, []string{"tool", "dir"}) {
		t.Errorf("argv = %v, want the command", gotArgv)
	}
	for _, want := range []string{
		"GOTOOLCHAIN=local", "GOWORK=off", "GOFLAGS=", "COREPACK_ENABLE_PROJECT_SPEC=0",
		"COREPACK_ENABLE_NETWORK=0", "COREPACK_ENABLE_DOWNLOAD_PROMPT=0", "npm_config_offline=true",
		"HOME=/home/box", "PATH=/bin/a:/usr/bin",
	} {
		if !slices.Contains(gotEnv, want) {
			t.Errorf("environment lacks %q: %v", want, gotEnv)
		}
	}
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "ECOSYSTEM_TEST_LEAK=") {
			t.Errorf("the host's environment reached the command: %q", kv)
		}
	}
}

// TestResolveCacheDirRunsAScript holds a real command to the rule, with os/exec:
// the script records its working directory, its entries and its environment, and
// prints the cache's directory. The working directory is fresh, empty, not the
// caller's, and gone once the resolver returns.
func TestResolveCacheDirRunsAScript(t *testing.T) {
	skipWithoutShell(t)
	scripts := t.TempDir()
	record := filepath.Join(scripts, "record")
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ECOSYSTEM_TEST_LEAK", "host")
	body := `{
echo "cwd=$(pwd -P)"
echo "entries=$(ls -A | wc -l | tr -d ' ')"
echo "env=$GOTOOLCHAIN $GOWORK [$GOFLAGS] $npm_config_offline $COREPACK_ENABLE_NETWORK $HOME leak=${ECOSYSTEM_TEST_LEAK:-none}"
} > '@RECORD@'
echo '@CACHE@'`
	body = strings.NewReplacer("@RECORD@", record, "@CACHE@", cache).Replace(body)
	prog := script(t, scripts, "probe", body)

	c := cacheWith(ecosystem.CacheDir{Command: []string{prog}})
	c.DirEnv = offlineDirEnv()
	loc, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{Home: "/home/box", Path: "/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(cache)
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != want || loc.Missing {
		t.Errorf("got %+v, want %q present", loc, want)
	}
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 {
		t.Fatalf("record = %q, want three lines", b)
	}
	cwd := strings.TrimPrefix(lines[0], "cwd=")
	if cwd == "" {
		t.Fatalf("no working directory in %q", b)
	}
	callerDir, _ := os.Getwd()
	if callerDir, err = filepath.EvalSymlinks(callerDir); err != nil {
		t.Fatal(err)
	}
	if cwd == callerDir || cwd == filepath.Dir(prog) {
		t.Errorf("the script ran in %q, the caller's or its own directory", cwd)
	}
	if got := lines[1]; got != "entries=0" {
		t.Errorf("working directory: %s, want empty", got)
	}
	if wantEnv := "env=local off [] true 0 /home/box leak=none"; lines[2] != wantEnv {
		t.Errorf("environment = %q, want %q", lines[2], wantEnv)
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Errorf("the working directory %q is still there after the resolver returned: %v", cwd, err)
	}
}

// TestResolveCacheDirLooksUpOnlyTheKeptPath holds a bare command's lookup to the
// PATH the resolver gives: a program in a forbidden directory is not found, and
// the same program in a kept one runs.
func TestResolveCacheDirLooksUpOnlyTheKeptPath(t *testing.T) {
	skipWithoutShell(t)
	project := t.TempDir()
	good := t.TempDir()
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	script(t, filepath.Join(project, "bin"), "tool", "echo /wrong")
	script(t, good, "tool", "echo '"+cache+"'")
	c := cacheWith(ecosystem.CacheDir{Command: []string{"tool", "dir"}})

	loc, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{
		Path:      filepath.Join(project, "bin") + ":" + good,
		Forbidden: []string{project},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(cache); loc.Path != want {
		t.Errorf("the kept PATH's tool ran: got %q, want %q", loc.Path, want)
	}

	_, err = ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{
		Path:      filepath.Join(project, "bin"),
		Forbidden: []string{project},
	})
	if !errors.Is(err, ecosystem.ErrCacheCommand) {
		t.Errorf("a program only in a forbidden directory: error = %v, want ErrCacheCommand", err)
	}
}

// TestResolveCacheDirDropsALinkIntoAForbiddenDir holds the PATH filter to the
// resolved path of an entry: a PATH entry that is a symlink into a forbidden
// directory is dropped, so a program only there is not found; a symlink elsewhere
// is kept, and its program runs.
func TestResolveCacheDirDropsALinkIntoAForbiddenDir(t *testing.T) {
	skipWithoutShell(t)
	project := t.TempDir()
	script(t, filepath.Join(project, "bin"), "tool", "echo /wrong")
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	good := t.TempDir()
	script(t, good, "tool", "echo '"+cache+"'")
	into := filepath.Join(t.TempDir(), "into")
	if err := os.Symlink(filepath.Join(project, "bin"), into); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(good, elsewhere); err != nil {
		t.Fatal(err)
	}
	c := cacheWith(ecosystem.CacheDir{Command: []string{"tool", "dir"}})

	_, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{
		Path:      into,
		Forbidden: []string{project},
	})
	if !errors.Is(err, ecosystem.ErrCacheCommand) {
		t.Errorf("a link into a forbidden directory: error = %v, want ErrCacheCommand", err)
	}

	loc, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{
		Path:      into + ":" + elsewhere,
		Forbidden: []string{project},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(cache); loc.Path != want {
		t.Errorf("the symlink elsewhere was not kept: got %q, want %q", loc.Path, want)
	}
}

// TestResolveCacheDirTimeoutIsHonoured holds a command that runs past its timeout
// to ErrCacheCommand and the deadline, and to a prompt return.
func TestResolveCacheDirTimeoutIsHonoured(t *testing.T) {
	skipWithoutShell(t)
	slow := script(t, t.TempDir(), "slow", "exec sleep 5")
	start := time.Now()
	_, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Command: []string{slow}}), ecosystem.ResolveOptions{Path: "/usr/bin:/bin", Timeout: 200 * time.Millisecond})
	elapsed := time.Since(start)
	if !errors.Is(err, ecosystem.ErrCacheCommand) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want ErrCacheCommand and the deadline", err)
	}
	if elapsed > 4*time.Second {
		t.Errorf("the timeout took %v; want about 200ms", elapsed)
	}
}

// TestResolveCacheDirOptionsRefused holds the options to what the resolver can
// honour: no negative timeout, and forbidden directories are absolute.
func TestResolveCacheDirOptionsRefused(t *testing.T) {
	c := cacheWith(ecosystem.CacheDir{Path: t.TempDir() + "/x"})
	for name, opts := range map[string]ecosystem.ResolveOptions{
		"a negative timeout":       {Timeout: -time.Second},
		"a relative forbidden dir": {Forbidden: []string{"project"}},
	} {
		if _, err := ecosystem.ResolveCacheDir(context.Background(), c, opts); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestResolveCacheDirPassesOnlyTheNamedVariables holds a command's environment to
// the variables it may have: the cache's own Env variable, those its DirPass
// names and the XDG homes, when the maker's environment sets them. An unlisted
// variable does not reach it, and the fixed values, the cache's DirEnv among
// them, win over a passed one of the same name.
func TestResolveCacheDirPassesOnlyTheNamedVariables(t *testing.T) {
	var gotEnv []string
	run := func(_ context.Context, _ string, env, _ []string) ([]byte, error) {
		gotEnv = env
		return []byte(t.TempDir() + "\n"), nil
	}
	c := ecosystem.Cache{Name: "tool", Access: ecosystem.Shared, Env: "TOOL_HOME", Dir: ecosystem.CacheDir{Command: []string{"tool"}},
		DirEnv:  map[string]string{"GOFLAGS": "", "GOTOOLCHAIN": "local"},
		DirPass: []string{"GOMODCACHE", "TOOL_HOME", "GOFLAGS", "GOTOOLCHAIN", "UNSET"},
	}
	opts := ecosystem.ResolveOptions{
		Environ: []string{
			"GOMODCACHE=/host/mod", "TOOL_HOME=/host/tool", "UNLISTED=secret",
			"GOFLAGS=-mod=mod", "GOTOOLCHAIN=go1.25.0", "PATH=/evil",
			"XDG_CACHE_HOME=/host/cache", "XDG_DATA_HOME=/host/data",
		},
		Path: "/usr/bin:/bin",
		Run:  run,
	}
	if _, err := ecosystem.ResolveCacheDir(context.Background(), c, opts); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GOMODCACHE=/host/mod", "TOOL_HOME=/host/tool", "GOTOOLCHAIN=local", "GOFLAGS=", "PATH=/usr/bin:/bin",
		"XDG_CACHE_HOME=/host/cache", "XDG_DATA_HOME=/host/data"} {
		if !slices.Contains(gotEnv, want) {
			t.Errorf("environment lacks %q: %v", want, gotEnv)
		}
	}
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "UNLISTED=") {
			t.Errorf("an unlisted variable reached the command: %q", kv)
		}
	}
	for _, name := range []string{"GOFLAGS", "GOTOOLCHAIN", "PATH"} {
		n := 0
		for _, kv := range gotEnv {
			if strings.HasPrefix(kv, name+"=") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s is set %d times, want once: %v", name, n, gotEnv)
		}
	}
}

// TestResolveCacheDirAddsNoVariableOfItsOwn holds a cache that names none to
// HOME, PATH and its Env: what a language needs, its entry says.
func TestResolveCacheDirAddsNoVariableOfItsOwn(t *testing.T) {
	var gotEnv []string
	run := func(_ context.Context, _ string, env, _ []string) ([]byte, error) {
		gotEnv = env
		return []byte(t.TempDir() + "\n"), nil
	}
	c := cacheWith(ecosystem.CacheDir{Command: []string{"tool"}})
	c.Env = "TOOL_HOME"
	var environ []string
	for _, name := range []string{"GOPATH", "GOMODCACHE", "CARGO_HOME", "UV_CACHE_DIR", "npm_config_cache", "PNPM_HOME", "TOOL_HOME"} {
		environ = append(environ, name+"=/host/"+name)
	}
	if _, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{Home: "/home/box", Path: "/bin", Environ: environ, Run: run}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"HOME=/home/box", "PATH=/bin", "TOOL_HOME=/host/TOOL_HOME"}; !slices.Equal(gotEnv, want) {
		t.Errorf("environment = %v, want %v", gotEnv, want)
	}
}

// TestResolveCacheDirVariablesRefused holds DirEnv and DirPass to variable names
// other than HOME and PATH, and values with no NUL, on a command dir alone. A
// refused cache runs nothing.
func TestResolveCacheDirVariablesRefused(t *testing.T) {
	command := ecosystem.CacheDir{Command: []string{"tool"}}
	literal := ecosystem.CacheDir{Path: t.TempDir() + "/x"}
	type test struct {
		name string
		dir  ecosystem.CacheDir
		env  map[string]string
		pass []string
	}
	tests := []test{
		{"a NUL in a value", command, map[string]string{"A": "x\x00y"}, nil},
		{"dir_env on a path", literal, map[string]string{"A": "x"}, nil},
		{"dir_pass on a path", literal, nil, []string{"A"}},
	}
	for _, name := range []string{"", "A=B", "A B", "1A", "A-B", "A\x00", "HOME", "PATH"} {
		tests = append(tests,
			test{fmt.Sprintf("dir_env names %q", name), command, map[string]string{name: "x"}, nil},
			test{fmt.Sprintf("dir_pass names %q", name), command, nil, []string{"OK", name}})
	}
	run := func(context.Context, string, []string, []string) ([]byte, error) {
		t.Error("the command ran")
		return nil, errors.New("must not run")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := cacheWith(tt.dir)
			c.DirEnv, c.DirPass = tt.env, tt.pass
			if loc, err := ecosystem.ResolveCacheDir(context.Background(), c, ecosystem.ResolveOptions{Run: run}); err == nil {
				t.Errorf("got %+v, want an error", loc)
			}
		})
	}
}

// TestResolveCacheDirLiteralSymlinkIsResolved holds a literal directory that is a
// symlink to be resolved as a command's is, and refused by where it resolves to: a
// link named as an ordinary cache that points at a credential directory is refused.
func TestResolveCacheDirLiteralSymlinkIsResolved(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	loc, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Path: link}), ecosystem.ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != want || loc.Missing {
		t.Errorf("got %+v, want the resolved %q, present", loc, want)
	}

	credential := filepath.Join(base, ".ssh")
	if err := os.Mkdir(credential, 0o700); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(base, "via")
	if err := os.Symlink(credential, via); err != nil {
		t.Fatal(err)
	}
	if _, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Path: via}), ecosystem.ResolveOptions{}); !errors.Is(err, ecosystem.ErrCacheRefused) {
		t.Errorf("a link to a credential directory: error = %v, want ErrCacheRefused", err)
	}
}
