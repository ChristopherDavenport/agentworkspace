package lifetime

import (
	"io"
	"testing"
	"testing/synctest"
	"time"
)

type closer struct {
	io.Writer
	closed int
}

func (c *closer) Close() error { c.closed++; return nil }

// The grace is whole while the input is open, and runs from the first
// Close, not a later one.
func TestInputLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &closer{Writer: io.Discard}
		in := &Input{WriteCloser: c}
		left := func(when string, want time.Duration) {
			t.Helper()
			if got := in.Left(Grace); got != want {
				t.Errorf("%s: %v left, want %v", when, got, want)
			}
		}
		time.Sleep(time.Minute)
		left("open", Grace)
		in.Close()
		left("just closed", Grace)
		time.Sleep(Grace / 2)
		in.Close()
		left("closed again", Grace/2)
		time.Sleep(Grace)
		left("long closed", -Grace/2)
		if c.closed != 2 {
			t.Errorf("closed %d times underneath, want each of the 2 passed on", c.closed)
		}
	})
}
