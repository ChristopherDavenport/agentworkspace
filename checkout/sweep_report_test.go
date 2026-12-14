package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestSweepReportsWhatEachReturnCarriedBack has a crashed place whose sweep returns
// it: the agent commits a file a review looks at, and the place's overlay holds a
// stray file, a discard. Swept carries the return's discards and review items. The
// second case has the pack's bundle refused by the landing, so the repository is
// refused for good with its bundle kept: the sweep reports the place returned, with
// the repository named in its Err, and the bundle's path in Returned.
func TestSweepReportsWhatEachReturnCarriedBack(t *testing.T) {
	cases := []struct {
		name    string
		garbage bool // the pack's bundle is not a bundle, so the landing refuses it
	}{
		{name: "landed", garbage: false},
		{name: "refused with its bundle kept", garbage: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, pd, _ := newSweepFixture(t)
			id, dir := madePlace(t, f)
			mf := mustManifest(t, dir)
			a, b := mf.Repos[0], mf.Repos[1]

			hostAlternates(t, a)
			gitRun(t, f.g, a.Clone, "config", "commit.gpgsign", "false")
			commit(t, f.g, a.Clone, "lefthook.yml", "pre-commit: true\n")
			commit(t, f.g, a.Clone, "agent.txt", "the agent's work\n")
			newA := gitRun(t, f.g, a.Clone, "rev-parse", "HEAD")
			bundle := "not a bundle"
			if !tc.garbage {
				data, err := os.ReadFile(bundleOf(t, f.g, a, "refs/heads/main"))
				if err != nil {
					t.Fatal(err)
				}
				bundle = string(data)
			}
			pd.answer = packAnswers(a, b, newA, bundle)
			writeFile(t, filepath.Join(mf.OutsideUpper, "stray.txt"), "a stray file\n")
			crashed(t, f, id)

			out, err := f.m.Sweep(ctx)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if len(out) != 1 || out[0].ID != id || out[0].Action != sweepReturned {
				t.Fatalf("Sweep = %+v, want the place returned", out)
			}
			got := out[0].Returned
			if got == nil {
				t.Fatal("the returned place carries no Returned")
			}
			if got.Discards.Total == 0 || !discardsListed(got, "stray.txt") {
				t.Errorf("Returned.Discards = %+v, want the stray file", got.Discards)
			}
			if len(got.Repos) != 2 {
				t.Fatalf("Returned.Repos = %+v, want both repositories", got.Repos)
			}
			if !tc.garbage {
				if out[0].Err != "" || got.Repos[0].Err != "" {
					t.Errorf("a landed return reports Err %q and repo err %q", out[0].Err, got.Repos[0].Err)
				}
				if len(got.Review) == 0 {
					t.Error("Returned.Review is empty, want the hook manager's config")
				}
				if head := gitRun(t, f.g, a.Path, "rev-parse", "--verify", "workspace/"+id+"/main"); head != newA {
					t.Errorf("workspace/%s/main = %s, want the agent's commit %s", id, head, newA)
				}
				return
			}
			ra := got.Repos[0]
			if ra.Err == "" || ra.Retryable || ra.Bundle == "" {
				t.Fatalf("a = %+v, want a refused landing that keeps its bundle", ra)
			}
			if _, err := os.Stat(ra.Bundle); err != nil {
				t.Errorf("the kept bundle %s is not on disk: %v", ra.Bundle, err)
			}
			if !strings.Contains(out[0].Err, a.Path) && !strings.Contains(out[0].Err, relTo(mf.Location, a.Path)) {
				t.Errorf("Swept.Err = %q, want it to name the repository that did not land", out[0].Err)
			}
			if !strings.Contains(out[0].Err, "did not land") {
				t.Errorf("Swept.Err = %q, want the summary of what did not land", out[0].Err)
			}
		})
	}
}

// discardsListed is whether the return's discards list a discard whose path ends in name.
func discardsListed(r *agentworkspace.Returned, name string) bool {
	for _, d := range r.Discards.Items {
		if strings.HasSuffix(d.Path, name) {
			return true
		}
	}
	return false
}
