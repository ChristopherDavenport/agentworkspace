//go:build docker

package checkout

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestDockerRunSeesThePersonsFilesAfterABuild: a build command rewrites a
// restored file, deletes another, puts a link where a directory was, makes a
// removed file again, makes a link of a node_modules and installs where the
// plan had removed an install. The run step sees the person's files, the file
// the build left alone as old as it was, and what was installed.
func TestDockerRunSeesThePersonsFilesAfterABuild(t *testing.T) {
	build := `stat -c %y kept_test.txt > {out}/mtime
echo forged > rewritten_test.txt
rm deleted_test.txt
mv dir copy && ln -s copy dir
echo back > conftest.py
mkdir -p node_modules/dep && echo installed > node_modules/dep/index.js
mkdir -p web && ln -s ../copy web/node_modules`
	run := `set -ex
grep -qx mine rewritten_test.txt
grep -qx mine deleted_test.txt
test ! -L dir
grep -qx mine dir/linked_test.txt
test ! -e conftest.py
grep -qx installed node_modules/dep/index.js
test ! -e web/node_modules && test ! -L web/node_modules
test "$(stat -c %y kept_test.txt)" = "$(cat {out}/mtime)"`
	for _, runtime := range []agentworkspace.Runtime{agentworkspace.RuntimeRunc, agentworkspace.RuntimeRunsc} {
		t.Run(string(runtime), func(t *testing.T) {
			p := newRealPlace(t, nil)
			p.runtime = runtime
			for _, name := range []string{"kept_test.txt", "rewritten_test.txt", "deleted_test.txt", "dir/linked_test.txt"} {
				commit(t, p.g, p.repo, name, "mine\n")
			}
			p.make(agentworkspace.MakeRequest{})
			p.run("sh", "-c", "echo agents > conftest.py && mkdir -p node_modules/dep && echo agents > node_modules/dep/index.js")
			res, err := p.m.Run(p.ctx, p.id, agentworkspace.Plan{
				Build:   []agentworkspace.PlanCommand{{Argv: []string{"sh", "-ec", build}}},
				Run:     []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", run}}},
				Restore: []string{"**/*_test.txt"},
				Remove:  []string{"conftest.py", "node_modules", "node_modules/**", "web/node_modules", "web/node_modules/**"},
			})
			if err != nil {
				t.Fatal(err)
			}
			for step, cs := range map[string][]agentworkspace.CommandResult{"build": res.Build.Commands, "run": res.Run.Commands} {
				if len(cs) != 1 || cs[0].Exit != 0 {
					out, _ := os.ReadFile(cs[0].Output)
					t.Errorf("%s = %+v: %s", step, cs, out)
				}
			}
			want := "5 put back or removed again before the run step: conftest.py, deleted_test.txt, dir/linked_test.txt, rewritten_test.txt, web/node_modules"
			if !strings.Contains(strings.Join(res.Notes, "\n"), want) {
				t.Errorf("notes = %q, want %q", res.Notes, want)
			}
			if !slices.Contains(res.Removed, "node_modules/dep/index.js") {
				t.Errorf("removed = %q, want the agent's install among them", res.Removed)
			}
		})
	}
}
