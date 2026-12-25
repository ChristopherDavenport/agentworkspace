//go:build docker

package checkout

import (
	"context"
	"os"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// TestDockerPlanRunsResolveWhatWasFetched: a module the host's empty module
// cache lacks is fetched into a place, and a plan's build and run steps resolve
// it offline, seeing nothing the agent wrote into the place's cache. So does a
// plan over a derived place, which also builds with it itself, and one after
// that place's own fetch of another module.
func TestDockerPlanRunsResolveWhatWasFetched(t *testing.T) {
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})
	source := p.c
	fetchInto := func(id, module string) {
		t.Helper()
		res, err := p.m.Fetch(p.ctx, id, agentworkspace.FetchRequest{Ecosystem: "go", Add: []string{module}})
		if err != nil || !res.Ran || res.Failed != "" {
			t.Fatalf("Fetch = %+v, %v", res, err)
		}
		if c := fetchedCache(t, res.Caches, "mod"); c.Err != "" || c.Brought == 0 || len(c.Notes) != 0 {
			t.Errorf("mod cache = %+v", c)
		}
	}
	fetchInto(p.id, goModule)
	p.run("sh", "-c", `echo mine > "$GOMODCACHE/agents-own"`)

	command := []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", `go build ./... && test ! -e "$GOMODCACHE/agents-own"`}}}
	plan := agentworkspace.Plan{Build: command, Run: command}
	passes := func(what, id string) {
		t.Helper()
		res, err := p.m.Run(p.ctx, id, plan)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for step, cs := range map[string][]agentworkspace.CommandResult{"build": res.Build.Commands, "run": res.Run.Commands} {
			if len(cs) != 1 || cs[0].Exit != 0 {
				out, _ := os.ReadFile(cs[0].Output)
				t.Errorf("%s, %s step = %+v: %s", what, step, cs, out)
			}
		}
	}
	passes("the place", p.id)

	var child *container.Container
	madeContainer = func(c *container.Container) { child = c }
	made, err := p.m.Derive(p.ctx, p.id, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.m.Abandon(context.WithoutCancel(p.ctx), made.ID) })
	inChild := func(script string) {
		t.Helper()
		o, e, code, err := child.Exec(p.ctx, []string{"sh", "-c", script}, nil, p.evalRepo, nil)
		if err != nil || code != 0 {
			t.Fatalf("in the derived place, %q: exit %d, %v, %s%s", script, code, err, o, e)
		}
	}
	passes("the derived place", made.ID)
	inChild(`go build ./... && test ! -e "$GOMODCACHE/agents-own"`)

	fetchInto(made.ID, "github.com/google/uuid@v1.6.0")
	inChild(`printf 'package main\n\nimport _ "github.com/google/uuid"\n' > uuid.go && go build ./...`)
	passes("the derived place after its fetch", made.ID)

	// The source's runs have only what was fetched into the source.
	o, _, code, err := source.Exec(p.ctx, []string{"sh", "-c", "cat go.mod"}, nil, p.evalRepo, nil)
	if err != nil || code != 0 {
		t.Fatalf("go.mod of the source: %d %v %s", code, err, o)
	}
	passes("the source again", p.id)
}
