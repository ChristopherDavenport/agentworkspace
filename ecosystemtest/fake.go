package ecosystemtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// FakePlace is a Place for tests that runs nothing and has no network. A command
// succeeds when every cache it mounts is warm. One that is not warm fails at
// once, with output that names it. It writes no shared cache.
type FakePlace struct{}

// Run answers c as the fake place does.
func (FakePlace) Run(ctx context.Context, c Command) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	for _, m := range c.Caches {
		if !m.Warm {
			return Outcome{
				Exit:   1,
				Output: fmt.Sprintf("%s: cache %s is cold; nothing is fetched in the place\n", strings.Join(c.Argv, " "), m.Name),
			}, nil
		}
	}
	return Outcome{}, nil
}

// FakeFetch returns a fetch.Runner for tests. It runs no command. It writes a
// marker file into each cache's staging directory, so the fetch's caches are
// there for the place, and reports that every command ran.
func FakeFetch() fetch.Runner {
	return fetch.RunnerFunc(func(_ context.Context, job fetch.Job) (fetch.Result, error) {
		for _, c := range job.Caches {
			dir := filepath.Join(job.Staging, c)
			if err := os.WriteFile(filepath.Join(dir, "fetched"), []byte("fake\n"), 0o600); err != nil {
				return fetch.Result{}, err
			}
		}
		return fetch.Result{Ran: len(job.Commands)}, nil
	})
}
