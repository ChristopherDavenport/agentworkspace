// Package checkout turns a location on the computer into what a place is
// made from: the walk of the repositories it holds, and the host's git
// runner, which every host git call goes through. It imports the standard
// library and the root package alone, and no dax package. The design is
// docs/checkout.md.
package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxStdout is the most output one git call may give, in bytes. A call that
// gives more fails.
const maxStdout = 64 << 20

// maxStderr is the most standard error one git call keeps, in bytes.
// Standard error past it is dropped; it is not a failure.
const maxStderr = 64 << 10

// errorLines is how many lines of standard error a failed call names.
const errorLines = 5

// waitDelay is how long a call waits, once its context has ended and git is
// killed, for its output pipes to close before they are closed by force.
const waitDelay = 5 * time.Second

// hostFlags are the options every host git call carries: no file system
// monitor, no hooks, no ssh command from the configuration, and no external
// protocol helpers.
var hostFlags = []string{
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.sshCommand=",
	"-c", "protocol.ext.allow=never",
}

// hostEnv are the variables NewGit sets. Each replaces any value the
// environment held under the same name.
var hostEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_ASKPASS=/bin/false",
	"GIT_PAGER=cat",
	"LC_ALL=C",
	"GIT_OPTIONAL_LOCKS=0",
}

// Git is the host's git: the executable and the environment every call runs
// with. Build it with NewGit. A Git whose Env is nil runs git with an empty
// environment, never the host's.
type Git struct {
	// Path is the git executable.
	Path string
	// Env is the environment of every call, as "NAME=value" entries.
	Env []string
	// flags are options every call carries after hostFlags, as -c settings.
	flags []string
}

// NoPersonConfig is a copy of g that reads none of the person's git
// configuration: no global file, no system file, no attributes file of theirs.
// So the filter drivers the person's configuration defines (git-lfs is the
// common one) are not known to it, and a "filter=" attribute in a tree names a
// driver that does not exist, so the content is written and read as it is
// stored. Use it for any host git call that reads or writes a work tree or an
// index over content an agent wrote: git applies the clean and smudge filters,
// and a long-running filter process, on checkout, add, status, diff and
// update-index, and a driver of the person's would run on the host over the
// agent's choice of files. The repository's own configuration still applies. A
// setting such a call needs is passed with -c, never by turning the global file
// back on.
func (g *Git) NoPersonConfig() *Git {
	env := g.Env
	for _, kv := range []string{
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
	} {
		env = setEnv(env, kv)
	}
	return &Git{
		Path:  g.Path,
		Env:   env,
		flags: append(slices.Clone(g.flags), "-c", "core.attributesFile=/dev/null"),
	}
}

// NewGit finds git on the PATH and builds the environment its calls run
// with. It drops every inherited variable whose name starts with GIT_, and
// keeps the rest, including HOME and XDG_CONFIG_HOME, so the person's global
// and system configuration still applies. It then sets GIT_TERMINAL_PROMPT=0,
// GIT_ASKPASS=/bin/false, GIT_PAGER=cat, LC_ALL=C and GIT_OPTIONAL_LOCKS=0,
// replacing any value those names held.
func NewGit() (*Git, error) {
	path, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("checkout: git: %w", err)
	}
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	for _, kv := range hostEnv {
		env = setEnv(env, kv)
	}
	return &Git{Path: path, Env: env}, nil
}

// setEnv returns env with kv in place of any entry of the same name.
func setEnv(env []string, kv string) []string {
	name, _, _ := strings.Cut(kv, "=")
	var out []string
	for _, e := range env {
		if n, _, _ := strings.Cut(e, "="); n != name {
			out = append(out, e)
		}
	}
	return append(out, kv)
}

// Run runs git with args in dir, and returns its standard output as git
// wrote it. The call carries hostFlags before args. A failure is an error
// naming the git subcommand and the last lines of its standard error, with
// terminal escapes and control characters removed. Output past 64 MiB is an
// error too.
func (g *Git) Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return g.run(ctx, dir, nil, nil, args...)
}

// RunInput is Run with stdin as the command's standard input, for the
// commands that read their arguments from it, such as --stdin.
func (g *Git) RunInput(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	return g.run(ctx, dir, stdin, nil, args...)
}

// RunWith is Run with env added to the call's environment, for this call
// alone. Each entry is "NAME=value", and it overrides any value the Git's
// environment holds under the same name. It is for a call that needs a
// variable of its own, such as a temporary index file.
func (g *Git) RunWith(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return g.run(ctx, dir, nil, env, args...)
}

// run is the one place a host git call is made.
func (g *Git) run(ctx context.Context, dir string, stdin io.Reader, env []string, args ...string) ([]byte, error) {
	verb := subcommand(args)
	full := append(append(append([]string{}, hostFlags...), g.flags...), args...)
	cmd := exec.CommandContext(ctx, g.Path, full...)
	cmd.Dir = dir
	// Go keeps the last value of a name that appears twice, so env overrides g.Env.
	cmd.Env = append(append([]string{}, g.Env...), env...)
	cmd.Stdin = stdin
	out := &capture{max: maxStdout}
	stderr := &capture{max: maxStderr, quiet: true}
	cmd.Stdout = out
	cmd.Stderr = stderr
	// A killed git can leave a child holding its pipes open, which would hold
	// Wait back until the child exits. After the context ends, the pipes are
	// closed once waitDelay has passed.
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	if out.over {
		return nil, &gitError{verb: verb, msg: fmt.Sprintf("its output passed %d bytes", maxStdout), cause: errOverflow}
	}
	if err != nil {
		return nil, &gitError{verb: verb, msg: lastLines(stderr.buf.String(), err), cause: err}
	}
	return out.buf.Bytes(), nil
}

// subcommand is the git subcommand in args: the first argument that is not
// the value of a -c option, nor a --git-dir or --work-tree option.
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c":
			i++
			continue
		case strings.HasPrefix(args[i], "--git-dir=") || strings.HasPrefix(args[i], "--work-tree="):
			continue
		}
		return args[i]
	}
	return ""
}

// errOverflow is what a capture returns past its limit, when it fails.
var errOverflow = errors.New("checkout: output past the limit")

// capture is an io.Writer that holds up to max bytes. Past max it fails, or
// when quiet, drops the rest and succeeds.
type capture struct {
	buf   bytes.Buffer
	max   int
	quiet bool
	over  bool
}

// Write holds p up to the limit.
func (c *capture) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) <= room {
		c.buf.Write(p)
		return len(p), nil
	}
	c.buf.Write(p[:room])
	if c.quiet {
		return len(p), nil
	}
	c.over = true
	return room, errOverflow
}

// gitError is a git call that failed: its subcommand, what it said, and the
// error the call returned. That is an *exec.ExitError when git exited, which
// Unwrap gives back, so errors.As reaches the exit status.
type gitError struct {
	verb, msg string
	cause     error
}

// Error names the subcommand and what git said.
func (e *gitError) Error() string {
	return "git " + e.verb + ": " + e.msg
}

// Unwrap is the error the call returned.
func (e *gitError) Unwrap() error {
	return e.cause
}

// gitMissing reports whether err is git's answer "no" (exit status 1): an
// unset config key, a HEAD that is detached, or a ref that is not there. Any
// other failure, including one that exits with another status, is not that
// answer.
func gitMissing(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}

// lastLines is the last errorLines lines of stderr, cleaned, or err's text
// when stderr says nothing.
func lastLines(stderr string, err error) string {
	clean := strings.TrimSpace(cleanText(stderr))
	if clean == "" {
		return err.Error()
	}
	lines := strings.Split(clean, "\n")
	if len(lines) > errorLines {
		lines = lines[len(lines)-errorLines:]
	}
	return strings.Join(lines, "\n")
}

// cleanText removes terminal escape sequences and control characters from s,
// keeping newlines and tabs.
func cleanText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// skipEscape returns the index just past the escape sequence that starts at
// s[i], which is ESC. A CSI sequence ends at its final byte, an OSC sequence
// at BEL or ESC backslash, and any other escape takes the byte after it.
func skipEscape(s string, i int) int {
	if i+1 >= len(s) {
		return i + 1
	}
	switch s[i+1] {
	case '[':
		j := i + 2
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
			j++
		}
		if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
			j++
		}
		return j
	case ']':
		for j := i + 2; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	default:
		if s[i+1] >= 0x40 && s[i+1] <= 0x7e {
			return i + 2
		}
		return i + 1
	}
}
