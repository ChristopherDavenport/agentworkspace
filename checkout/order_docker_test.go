//go:build docker

package checkout

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestDockerRunKeepsTheOrderOfOutputs: a build command and a run command each
// write standard output and standard error in turn, in short writes, some
// ending no line, and their output files hold them in the order written; a
// program that is not there is status 127 in both steps. CI does not run it: of
// this package's docker tests it runs TestDockerRW* alone.
func TestDockerRunKeepsTheOrderOfOutputs(t *testing.T) {
	const rounds = 1000
	script := fmt.Sprintf(`i=0; while [ $i -lt %d ]; do `+
		`printf 'out%%d ' $i; printf 'err%%d\n' $i >&2; printf 'more%%d\n' $i; printf 'last%%d ' $i >&2; `+
		`i=$((i+1)); done`, rounds)
	var want strings.Builder
	for i := range rounds {
		fmt.Fprintf(&want, "out%d err%d\nmore%d\nlast%d ", i, i, i, i)
	}
	for _, runtime := range []agentworkspace.Runtime{agentworkspace.RuntimeRunc, agentworkspace.RuntimeRunsc} {
		t.Run(string(runtime), func(t *testing.T) {
			p := newRealPlace(t, nil)
			p.runtime = runtime
			p.make(agentworkspace.MakeRequest{})
			commands := []agentworkspace.PlanCommand{
				{Argv: []string{"sh", "-c", script}},
				{Argv: []string{"agentworkspace-missing"}},
			}
			res, err := p.m.Run(p.ctx, p.id, agentworkspace.Plan{Build: commands, Run: commands})
			if err != nil {
				t.Fatal(err)
			}
			for step, got := range map[string][]agentworkspace.CommandResult{"build": res.Build.Commands, "run": res.Run.Commands} {
				if len(got) != 2 || got[0].Exit != 0 || got[1].Exit != 127 {
					t.Fatalf("%s = %+v, want statuses 0 and 127", step, got)
				}
				out, err := os.ReadFile(got[0].Output)
				if err != nil {
					t.Fatal(err)
				}
				if s, w := string(out), want.String(); s != w {
					at := 0
					for at < len(s) && at < len(w) && s[at] == w[at] {
						at++
					}
					near := func(s string) string { return s[max(0, at-40):min(len(s), at+40)] }
					t.Errorf("%s: the output left the order at byte %d of %d: got %q, want %q", step, at, len(w), near(s), near(w))
				}
			}
		})
	}
}
