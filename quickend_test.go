package agentworkspace

import (
	"bufio"
	"context"
	"os"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/internal/lifetime"
)

// A process whose input closed a grace ago is not waited on for that
// again: its end goes to the signals at once, and it still has its time
// to shut down at the first of them.
func TestCloseDoesNotWaitAgainForALongClosedInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  Command
	}{
		{"pipes", Command{}},
		{"terminal", Command{Terminal: &TerminalSize{Rows: 24, Cols: 80}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cmd.Terminal != nil && !hasTerminal(t) {
				t.Skip("no terminal here")
			}
			l, dir := local(t, []string{"PATH=" + os.Getenv("PATH")})
			tc.cmd.Args = []string{"sh", "-c", `trap 'sleep 0.3; echo clean > done; exit 0' INT; echo up; while :; do sleep 0.05; done`}
			p, err := l.Start(context.Background(), tc.cmd)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bufio.NewReader(p.Stdout()).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			lp := p.(*localProcess)
			lp.stdin = lifetime.ClosedInput(lp.stdin, time.Now().Add(-grace))
			began := time.Now()
			p.Close()
			if took := time.Since(began); took >= grace {
				t.Errorf("Close took %v, a grace (%v) for an input closed that long ago", took, grace)
			}
			if b, _ := os.ReadFile(dir + "/done"); string(b) != "clean\n" {
				t.Errorf("the process left %q, want its own clean shutdown", b)
			}
		})
	}
}

// A filter that works on after the end of its input still has a grace for it
// when that end is the Close itself.
func TestCloseWaitsForAFilterWhoseInputItEnds(t *testing.T) {
	l, dir := local(t, []string{"PATH=" + os.Getenv("PATH")})
	p, err := l.Start(context.Background(), Command{Args: []string{"sh", "-c", "echo up; cat > /dev/null; sleep 0.5; echo ok > done"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(p.Stdout()).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if b, _ := os.ReadFile(dir + "/done"); string(b) != "ok\n" {
		t.Errorf("the filter left %q, want what it does after its input", b)
	}
}

func hasTerminal(t *testing.T) bool {
	t.Helper()
	m, s, err := openTerminal(TerminalSize{Rows: 1, Cols: 1})
	if err != nil {
		return false
	}
	m.Close()
	s.Close()
	return true
}
