package container

import (
	"bytes"
	"context"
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
// subcommand, the code, and the first lines of its standard error. The text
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
