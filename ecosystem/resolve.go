package ecosystem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// DefaultResolveTimeout bounds a cache's command when ResolveOptions gives no
// Timeout.
const DefaultResolveTimeout = 10 * time.Second

const (
	// resolveOutputLimit bounds the stdout a cache's command may give.
	resolveOutputLimit = 4 << 10
	// resolveWaitDelay is how long a command's output may stay open after the
	// command is killed at its timeout.
	resolveWaitDelay = 2 * time.Second
)

var (
	// ErrCacheRefused is an error for a cache directory that is a credential or a
	// whole home directory, which a place never mounts.
	ErrCacheRefused = errors.New("a credential or a whole home directory is not a cache")
	// ErrCacheCommand is an error for a cache command that did not print exactly
	// one absolute directory: it failed, timed out, printed nothing, a relative
	// path or more than one line, or printed more than the output limit.
	ErrCacheCommand = errors.New("the cache's command did not print one absolute directory")
)

// ResolveOptions say how a cache's host directory is resolved.
type ResolveOptions struct {
	// Home is the HOME the cache's command runs with. Empty leaves HOME unset.
	Home string
	// Path is the PATH the command runs with. Entries that are empty or relative,
	// and entries inside a Forbidden directory by their cleaned or their resolved
	// (symlink-free) path, are dropped, so the command finds nothing in the project
	// or the place.
	Path string
	// Forbidden are absolute directories a PATH entry may not be in or under, such
	// as the project's own directory.
	Forbidden []string
	// Environ is the maker's environment, as KEY=VALUE strings. A cache's command
	// gets from it only its own Env variable, those its DirPass names, and
	// XDG_CACHE_HOME and XDG_DATA_HOME. Nothing else reaches the command, and
	// HOME, PATH and the cache's DirEnv win over any of them.
	Environ []string
	// Timeout bounds the command. Zero means DefaultResolveTimeout.
	Timeout time.Duration
	// Run, when set, runs a cache's command in place of os/exec, so tests need no
	// process. dir is the empty directory the command runs in, env is its whole
	// environment and argv the command. Its output is checked as the command's.
	Run func(ctx context.Context, dir string, env, argv []string) ([]byte, error)
}

// CacheLocation is where a cache is on the host.
type CacheLocation struct {
	// Path is the directory, absolute and clean. A command's directory has its
	// symlinks resolved when it exists; a literal one is only cleaned.
	Path string
	// Missing says the directory does not exist yet, which is not an error: a
	// maker decides what to do about it. Path is where it will be.
	Missing bool
}

// ResolveCacheDir is the host directory of c, as the maker needs it to put the
// cache in a place. A literal Dir is cleaned and has its symlinks resolved when it
// exists. A command Dir is run with os/exec (or opts.Run) under these rules: in a
// fresh empty temporary directory, removed after, never the caller's working
// directory; with a minimal environment of HOME and PATH from opts, c.DirEnv,
// and of the variables of opts.Environ only those c.Env, c.DirPass and
// passedVariables name; with its PATH filtered as ResolveOptions.Path says; in a
// process group of its own, which is killed whole at the timeout, with its stderr
// discarded and its stdout bounded. Its output must be exactly one absolute line,
// which is cleaned and has its symlinks resolved. Either way the directory is
// refused if it is a credential or a whole home (credentialDir), by its name and
// by where it resolves to, with ErrCacheRefused. A command that fails gives
// ErrCacheCommand. A DirEnv or DirPass the fields' comments do not allow, and
// either on a literal Dir, is an error, and nothing runs.
func ResolveCacheDir(ctx context.Context, c Cache, opts ResolveOptions) (CacheLocation, error) {
	forbidden, err := checkResolveOptions(opts)
	if err != nil {
		return CacheLocation{}, err
	}
	opts.Forbidden = forbidden
	switch {
	case c.Dir.Path != "" && c.Dir.Command != nil:
		return CacheLocation{}, fmt.Errorf("cache %q: give a path or a command, not both", c.Name)
	case c.Dir.Command != nil:
		if err := checkDirVariables(c); err != nil {
			return CacheLocation{}, err
		}
		return resolveCommand(ctx, c, opts)
	case c.Dir.Path != "":
		if len(c.DirEnv) > 0 || len(c.DirPass) > 0 {
			return CacheLocation{}, fmt.Errorf("cache %q: dir_env and dir_pass are for a command dir, and %q is a path", c.Name, c.Dir.Path)
		}
		return resolveLiteral(c)
	}
	return CacheLocation{}, fmt.Errorf("cache %q: give a path or a command", c.Name)
}

// resolveLiteral is a literal cache directory: absolute, cleaned, with its
// symlinks resolved when it exists, and not a credential or a whole home, by its
// name as given and by where it resolves to. A missing directory is kept as
// given, as a command's is.
func resolveLiteral(c Cache) (CacheLocation, error) {
	p := c.Dir.Path
	if !filepath.IsAbs(p) || strings.Contains(p, homePlaceholder) {
		return CacheLocation{}, fmt.Errorf("cache %q dir %q: want an absolute host path with no %s", c.Name, p, homePlaceholder)
	}
	clean := filepath.Clean(p)
	if err := refuseCacheDir(c.Name, clean); err != nil {
		return CacheLocation{}, err
	}
	resolved, err := filepath.EvalSymlinks(clean)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case missing:
		resolved = clean
	case err != nil:
		return CacheLocation{}, fmt.Errorf("cache %q dir %q: %w", c.Name, clean, err)
	}
	if err := refuseCacheDir(c.Name, resolved); err != nil {
		return CacheLocation{}, err
	}
	return CacheLocation{Path: resolved, Missing: missing}, nil
}

// resolveCommand runs a command Dir and checks what it prints.
func resolveCommand(ctx context.Context, c Cache, opts ResolveOptions) (CacheLocation, error) {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultResolveTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ecosystem-cache-")
	if err != nil {
		return CacheLocation{}, fmt.Errorf("cache %q: a temporary directory to run its command in: %w", c.Name, err)
	}
	defer os.RemoveAll(dir)
	own, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return CacheLocation{}, fmt.Errorf("cache %q: %w", c.Name, err)
	}
	env := resolveEnv(c, opts)
	run := opts.Run
	if run == nil {
		run = runCommand
	}
	out, err := run(ctx, dir, env, slices.Clone(c.Dir.Command))
	if err != nil {
		return CacheLocation{}, fmt.Errorf("cache %q: %w: %w", c.Name, ErrCacheCommand, err)
	}
	if len(out) > resolveOutputLimit {
		return CacheLocation{}, fmt.Errorf("cache %q: %w: more than %d bytes of output", c.Name, ErrCacheCommand, resolveOutputLimit)
	}
	line := strings.TrimSuffix(string(out), "\n")
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return CacheLocation{}, fmt.Errorf("cache %q: %w: want exactly one non-empty line, not %q", c.Name, ErrCacheCommand, out)
	}
	if !filepath.IsAbs(line) {
		return CacheLocation{}, fmt.Errorf("cache %q: %w: %q is not an absolute path", c.Name, ErrCacheCommand, line)
	}
	clean := filepath.Clean(line)
	p, err := filepath.EvalSymlinks(clean)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case missing:
		p = clean
	case err != nil:
		return CacheLocation{}, fmt.Errorf("cache %q dir %q: %w", c.Name, clean, err)
	}
	for _, q := range []string{clean, p} {
		if within(q, dir) || within(q, own) {
			return CacheLocation{}, fmt.Errorf("cache %q: %w: %q is the directory the command ran in", c.Name, ErrCacheCommand, q)
		}
		if err := refuseCacheDir(c.Name, q); err != nil {
			return CacheLocation{}, err
		}
	}
	if !missing {
		fi, err := os.Stat(p)
		if err != nil {
			return CacheLocation{}, fmt.Errorf("cache %q dir %q: %w", c.Name, p, err)
		}
		if !fi.IsDir() {
			return CacheLocation{}, fmt.Errorf("cache %q: %w: %q is not a directory", c.Name, ErrCacheCommand, p)
		}
	}
	return CacheLocation{Path: p, Missing: missing}, nil
}

// checkResolveOptions refuses options the resolver cannot honour, and returns
// Forbidden cleaned.
func checkResolveOptions(opts ResolveOptions) ([]string, error) {
	if opts.Timeout < 0 {
		return nil, fmt.Errorf("resolve: timeout %v: want zero (the default) or a positive duration", opts.Timeout)
	}
	out := make([]string, 0, len(opts.Forbidden))
	for _, f := range opts.Forbidden {
		if !filepath.IsAbs(f) {
			return nil, fmt.Errorf("resolve: forbidden %q: want an absolute directory", f)
		}
		out = append(out, filepath.Clean(f))
	}
	return out, nil
}

// passedVariables are the host variables every cache's command may see, beside
// those the cache names: the XDG homes, which are no one language's.
var passedVariables = []string{"XDG_CACHE_HOME", "XDG_DATA_HOME"}

// variableName is the form of a name DirEnv and DirPass may hold.
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkDirVariables refuses a DirEnv or a DirPass that names something that is
// not a variable, or HOME or PATH, which the maker gives, and a value that holds
// a NUL.
func checkDirVariables(c Cache) error {
	check := func(field, name string) error {
		switch {
		case !variableName.MatchString(name):
			return fmt.Errorf("cache %q %s %q: want a variable name", c.Name, field, name)
		case name == "HOME" || name == "PATH":
			return fmt.Errorf("cache %q %s %q: HOME and PATH are the maker's", c.Name, field, name)
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(c.DirEnv)) {
		if err := check("dir_env", name); err != nil {
			return err
		}
		if strings.ContainsRune(c.DirEnv[name], 0) {
			return fmt.Errorf("cache %q dir_env %q: its value holds a NUL", c.Name, name)
		}
	}
	for _, name := range c.DirPass {
		if err := check("dir_pass", name); err != nil {
			return err
		}
	}
	return nil
}

// resolveEnv is the whole environment a cache's command runs with: the fixed
// values, which are c.DirEnv, HOME and the kept PATH, then each of c.Env,
// c.DirPass and passedVariables that opts.Environ sets, unless a value already
// names it.
func resolveEnv(c Cache, opts ResolveOptions) []string {
	var env []string
	for _, name := range slices.Sorted(maps.Keys(c.DirEnv)) {
		env = append(env, name+"="+c.DirEnv[name])
	}
	if opts.Home != "" {
		env = append(env, "HOME="+opts.Home)
	}
	env = append(env, "PATH="+keptPath(opts.Path, opts.Forbidden))
	names := slices.Concat([]string{c.Env}, c.DirPass, passedVariables)
	for _, name := range names {
		if name == "" || strings.Contains(name, "=") || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") }) {
			continue
		}
		if v, ok := lookupEnviron(opts.Environ, name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// lookupEnviron is the value of name in environ (KEY=VALUE strings), the last one
// given, and whether it is there.
func lookupEnviron(environ []string, name string) (string, bool) {
	var v string
	var ok bool
	for _, kv := range environ {
		if rest, found := strings.CutPrefix(kv, name+"="); found {
			v, ok = rest, true
		}
	}
	return v, ok
}

// keptPath is path without its empty and relative entries, and without those
// inside a forbidden directory. An entry is inside one when its cleaned path is, or
// when the path it resolves to through symbolic links is (where it resolves), so a
// link into a forbidden directory is dropped too.
func keptPath(path string, forbidden []string) string {
	var kept []string
	dirs := forbiddenForms(forbidden)
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		d := filepath.Clean(dir)
		if inForbidden(d, dirs) {
			continue
		}
		if r, err := filepath.EvalSymlinks(d); err == nil && inForbidden(r, dirs) {
			continue
		}
		kept = append(kept, d)
	}
	return strings.Join(kept, string(filepath.ListSeparator))
}

// forbiddenForms is each forbidden directory in the forms a PATH entry is checked
// against: its cleaned path, and its resolved path when it exists.
func forbiddenForms(forbidden []string) []string {
	var out []string
	for _, f := range forbidden {
		out = append(out, filepath.Clean(f))
		if r, err := filepath.EvalSymlinks(f); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// inForbidden reports whether p is, or is under, one of dirs (forbiddenForms).
func inForbidden(p string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(f string) bool { return within(p, f) })
}

// within reports whether p is dir or under it. Both are clean and absolute.
func within(p, dir string) bool {
	if dir == string(filepath.Separator) {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

// credentialHomes are the names a literal cache directory must not have: a
// credential file, a credential directory, or a whole tool home that holds them
// (the cargo home is ~/.cargo, which holds credentials.toml). A cache is one
// directory under such a home, mounted with Under.
//
// Some of these belong to one language, and they stay here all the same: this is
// a refusal, and an implementation must not be able to switch it off by leaving a
// name out.
var credentialHomes = []string{"credentials.toml", "credentials", ".ssh", ".gnupg", ".docker", ".aws", ".npmrc", ".cargo"}

// credentialDir reports whether a literal host directory is a credential, or a
// whole home directory a place never mounts: one of credentialHomes by its last
// element; the root, /home, /root, /Users; or a path exactly one element under
// /home or /Users, which is a user's home. A command's directory is checked when
// the maker resolves it, since its output is not known here.
func credentialDir(p string) bool {
	if slices.Contains(credentialHomes, path.Base(p)) {
		return true
	}
	switch p {
	case "/", "/home", "/root", "/Users":
		return true
	}
	for _, parent := range []string{"/home/", "/Users/"} {
		if rest, ok := strings.CutPrefix(p, parent); ok && rest != "" && !strings.Contains(rest, "/") {
			return true
		}
	}
	return false
}

// refuseCacheDir is ErrCacheRefused when p is a credential or a whole home.
func refuseCacheDir(name, p string) error {
	if credentialDir(p) {
		return fmt.Errorf("cache %q dir %q: %w", name, p, ErrCacheRefused)
	}
	return nil
}

// runCommand is the default runner: argv in dir with env, its program looked up
// on env's PATH, killed at ctx's end, its stdout bounded and its stderr dropped.
func runCommand(ctx context.Context, dir string, env, argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("an empty command")
	}
	prog, err := lookPathIn(argv[0], env)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, prog)
	cmd.Args = argv
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = resolveWaitDelay
	ownGroup(cmd)
	var out limitedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", argv[0], ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w", argv[0], err)
	}
	if out.over {
		return nil, fmt.Errorf("more than %d bytes of output", resolveOutputLimit)
	}
	return out.buf.Bytes(), nil
}

// lookPathIn finds an executable name on the PATH in env. A name with a slash
// must be absolute. The search never uses the caller's PATH.
func lookPathIn(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("command %q: want a bare name or an absolute path", name)
		}
		return name, nil
	}
	var pathVal string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
		}
	}
	for _, dir := range filepath.SplitList(pathVal) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("command %q: not found on the PATH the resolver gives", name)
}

// limitedBuffer keeps the first resolveOutputLimit bytes written to it and
// notes when more came.
type limitedBuffer struct {
	buf  bytes.Buffer
	over bool
}

// Write keeps what fits and discards the rest, so the command is never stopped
// by the writer; the caller refuses the output when over is set.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := resolveOutputLimit - b.buf.Len()
	if len(p) > room {
		if room > 0 {
			b.buf.Write(p[:room])
		}
		b.over = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}
