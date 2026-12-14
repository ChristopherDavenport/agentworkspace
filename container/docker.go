package container

import (
	"context"
	"io"
)

// Docker runs the docker CLI with args, feeding it stdin when stdin is not
// nil, and returns what it wrote to standard output and standard error and
// the error the run ended with. The lifecycle takes one; a test gives a
// fake, so it needs no docker.
type Docker interface {
	Run(ctx context.Context, args []string, stdin io.Reader) (stdout, stderr []byte, err error)
}
