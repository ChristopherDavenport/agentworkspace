package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// maxMessage bounds the stderr text an error carries.
const maxMessage = 2000

// CLI is the default Docker: the docker command on PATH, run with
// exec.CommandContext, so a cancelled context ends the docker command (a
// container a command started in is not ended by that: Close and the
// lifecycle do that). Its standard output and standard error are written to
// the writers as docker prints them, with nothing kept. A command that exits
// with a code returns that code and no error; one that could not run, or that
// the context ended, returns -1 and an error that names the docker subcommand
// and wraps the command's own error.
type CLI struct{}

// waitDelay bounds how long a docker command's pipes may stay open after it
// has exited, or after the context ended and it was killed, so a process of
// its own that holds them cannot keep Run waiting.
const waitDelay = 5 * time.Second

// CLI is an EnvDocker.
var _ EnvDocker = CLI{}

// Run runs docker with args and stdin (nil is an empty input), writing what
// it prints to stdout and stderr (nil discards it).
func (c CLI) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return c.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

// RunEnv is Run with env, NAME=value entries, added to the environment docker
// runs in: the process's own environment (os.Environ) with env over it, so an
// entry takes the place of a variable of the same name. docker copies a
// variable named by -e NAME from that environment, so a secret's value reaches
// the container without being in the command line.
func (CLI) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdin = stdin
	cmd.Stdout = orDiscard(stdout)
	cmd.Stderr = orDiscard(stderr)
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return -1, ctx.Err()
	case errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() >= 0:
		// docker exited, and a process of its own kept its pipes open past
		// WaitDelay: docker's exit code is the result, as it is without that.
		return cmd.ProcessState.ExitCode(), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() >= 0 {
		return ee.ExitCode(), nil
	}
	return -1, fmt.Errorf("container: docker %s: %w", subcommand(args), err)
}

// orDiscard is w, or a writer that discards what it is given when w is nil.
func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// subcommand is the first argument, docker's subcommand, or "" for none.
func subcommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// lastLines is the last n non-blank lines of s, trimmed, joined with newlines.
// A failing docker command often prints its progress first (an image pull's
// layers, say) and its error last, so the end is what an error keeps. It is
// cut to maxMessage bytes from the front, keeping the end.
func lastLines(s string, n int) string {
	var keep []string
	all := strings.Split(s, "\n")
	for i := len(all) - 1; i >= 0 && len(keep) < n; i-- {
		if line := strings.TrimSpace(all[i]); line != "" {
			keep = append([]string{line}, keep...)
		}
	}
	msg := strings.Join(keep, "\n")
	if len(msg) > maxMessage {
		cut := len(msg) - maxMessage
		for cut < len(msg) && !utf8.RuneStart(msg[cut]) {
			cut++
		}
		msg = "…" + msg[cut:]
	}
	return msg
}
