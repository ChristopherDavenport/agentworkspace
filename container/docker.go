package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Docker runs the docker CLI with args, feeding it stdin when stdin is not
// nil, and writes what it prints to stdout and stderr as it prints it. It
// returns the process's exit code, which is docker's own: an exit code is not
// an error. err is set only when docker could not be run or the context
// ended, and then exit is -1. The lifecycle takes one; a test gives a fake,
// so it needs no docker.
type Docker interface {
	Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (exit int, err error)
}

// EnvDocker is a Docker that can run a command with variables added to the
// docker process's own environment. env is NAME=value entries, which take the
// place of the process's variable of the same name. Run is RunEnv with none.
// A configuration with Config.SecretEnv needs one: its values go in env and
// never in args, and a Docker that is not an EnvDocker is refused, never
// handed the values in args instead.
type EnvDocker interface {
	Docker
	RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (exit int, err error)
}

// runEnv runs docker through d with env added to its environment. With no env
// it is d.Run. With env, d must be an EnvDocker: any other is an error, and
// the command is not run.
func runEnv(ctx context.Context, d Docker, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(env) == 0 {
		return d.Run(ctx, args, stdin, stdout, stderr)
	}
	ed, ok := d.(EnvDocker)
	if !ok {
		return -1, errNotEnvDocker
	}
	return ed.RunEnv(ctx, env, args, stdin, stdout, stderr)
}

// errNotEnvDocker is the refusal of a Docker that cannot carry a secret.
var errNotEnvDocker = errors.New("container: the configuration has secret environment variables, which need a Docker that is an EnvDocker, and this one is not")

// checkEnvDocker refuses d, before anything is made, when it is not an
// EnvDocker and an entry of entries has a secret's name in c.
func (c Config) checkEnvDocker(d Docker, entries []string) error {
	if _, ok := d.(EnvDocker); !ok && c.hasSecret(entries) {
		return errNotEnvDocker
	}
	return nil
}

// MaxOutput is the most Exec and Run return of each of a command's standard
// output and standard error, marker included. A stream longer than that is
// cut, and its result ends with a line that says how many bytes were kept.
// The CLI itself keeps nothing; the bounded results are built over the
// streams.
const MaxOutput = 1 << 20

// captureLimit is the most a capture keeps of one stream: MaxOutput less the
// room its cut marker takes, so a bounded result is at most MaxOutput bytes.
const captureLimit = MaxOutput - 64

// capture is a writer that keeps the first captureLimit bytes it is given and
// counts all of them. Its bytes are the bounded result of a stream: what it
// kept, and when it cut anything, a final line that says how many bytes it
// kept.
type capture struct {
	buf   bytes.Buffer
	total int
}

// Write keeps what fits and reports every write as complete, so docker is
// never held up writing.
func (c *capture) Write(p []byte) (int, error) {
	c.total += len(p)
	if room := captureLimit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// bytes is the bounded stream: all of it when it fits, or the first
// captureLimit bytes then "[output cut at N bytes]", N being the bytes kept.
func (c *capture) bytes() []byte {
	out := slices.Clone(c.buf.Bytes())
	if c.total <= captureLimit {
		return out
	}
	marker := fmt.Sprintf("[output cut at %d bytes]\n", len(out))
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, marker...)
}

// text is what the capture kept, as a string.
func (c *capture) text() string {
	return c.buf.String()
}

// dockerFailure is a docker command that exited with a non-zero code: its
// subcommand, the code, and the last lines of its standard error. The text
// is what the lifecycle matches, such as "No such container".
type dockerFailure struct {
	sub  string
	exit int
	msg  string
}

func (e *dockerFailure) Error() string {
	if e.msg == "" {
		return fmt.Sprintf("docker %s: exit status %d", e.sub, e.exit)
	}
	return fmt.Sprintf("docker %s: exit status %d: %s", e.sub, e.exit, e.msg)
}
