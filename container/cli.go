package container

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// MaxOutput is the most a CLI keeps of each of docker's standard output and
// standard error. Output past it is read and dropped, so docker is never
// held up writing, and the returned bytes are the first MaxOutput of it.
const MaxOutput = 1 << 20

// maxMessage bounds the stderr text an error carries.
const maxMessage = 2000

// CLI is the default Docker: the docker command on PATH, run with
// exec.CommandContext, so a cancelled context ends the docker command
// (a container a command started in is not ended by that: Close and the
// lifecycle do that). It keeps at most MaxOutput of each stream. A command
// that fails returns an error that names the docker subcommand and the
// first lines of its standard error, and wraps the command's own error, so
// errors.As still finds an *exec.ExitError and its exit code.
type CLI struct{}

// Run runs docker with args and stdin (nil is an empty input).
func (CLI) Run(ctx context.Context, args []string, stdin io.Reader) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = stdin
	var so, se capped
	so.max, se.max = MaxOutput, MaxOutput
	cmd.Stdout, cmd.Stderr = &so, &se
	if err := cmd.Run(); err != nil {
		msg := firstLines(se.buf.String(), 3)
		if msg == "" {
			msg = err.Error()
		}
		return so.buf.Bytes(), se.buf.Bytes(), &cliError{sub: subcommand(args), msg: msg, err: err}
	}
	return so.buf.Bytes(), se.buf.Bytes(), nil
}

// cliError is a failed docker command: its message is docker's own words,
// and Unwrap is the command's error.
type cliError struct {
	sub, msg string
	err      error
}

func (e *cliError) Error() string {
	return fmt.Sprintf("docker %s: %s", e.sub, e.msg)
}

func (e *cliError) Unwrap() error { return e.err }

// capped is a writer that keeps its first max bytes and drops the rest,
// reporting every write as complete.
type capped struct {
	buf bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// subcommand is the first argument, docker's subcommand, or "" for none.
func subcommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// firstLines is the first n non-blank lines of s, trimmed, joined with
// newlines and cut to maxMessage bytes.
func firstLines(s string, n int) string {
	var keep []string
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			keep = append(keep, line)
			if len(keep) == n {
				break
			}
		}
	}
	msg := strings.Join(keep, "\n")
	if len(msg) > maxMessage {
		msg = msg[:maxMessage] + "…"
	}
	return msg
}
