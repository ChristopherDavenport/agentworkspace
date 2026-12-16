package checkout

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestMakeInRWModeSetsHuskyOff: the container of an rw place that holds a
// husky directory has HUSKY=0 in its environment, unless the maker sets HUSKY.
func TestMakeInRWModeSetsHuskyOff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, g *Git, app string)
		env   []string // the maker's
		want  []string // the HUSKY entries of the place's environment
	}{
		{
			name:  "husky 9",
			build: func(t *testing.T, g *Git, app string) { husky9(t, g, app, ".husky") },
			want:  []string{"HUSKY=0"},
		},
		{
			name:  "husky in another directory",
			build: func(t *testing.T, g *Git, app string) { husky9(t, g, app, ".config/husky") },
			want:  []string{"HUSKY=0"},
		},
		{
			name:  "a .husky core.hooksPath does not name",
			build: commitHusky,
			want:  []string{"HUSKY=0"},
		},
		{
			name:  "no husky",
			build: func(t *testing.T, g *Git, app string) {},
		},
		{
			name:  "the maker's HUSKY wins",
			build: func(t *testing.T, g *Git, app string) { husky9(t, g, app, ".husky") },
			env:   []string{"HUSKY=1"},
			want:  []string{"HUSKY=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			root := resolvedTemp(t)
			app := filepath.Join(root, "app")
			newRepo(t, g, app)
			tc.build(t, g, app)
			d := newFakeDocker()
			m := makerIn(t, g, root, d)
			m.o.Env = tc.env
			req := makeRequest(app)
			req.Mode = agentworkspace.ModeRW
			if _, err := m.Make(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			run := requireCalls(t, d, "run -d --init", true)[0]
			if got := huskyEntries(strings.Fields(run)); !slices.Equal(got, tc.want) {
				t.Errorf("the place's HUSKY entries = %q, want %q", got, tc.want)
			}
		})
	}
}

// huskyEntries are the entries of args that set HUSKY.
func huskyEntries(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "HUSKY=") {
			out = append(out, a)
		}
	}
	return out
}

// TestExecArgvHusky: a command in an rw place with a husky directory gets
// HUSKY=0, unless the command or the maker sets HUSKY. A HUSKY the maker sets
// is one the place sets, so a command that gives one is refused. A place whose manifest
// records no husky directory, as one made by an earlier release, gets none.
func TestExecArgvHusky(t *testing.T) {
	for _, tc := range []struct {
		name    string
		maker   []string
		req     []string
		earlier bool // the manifest is as an earlier release wrote it
		want    []string
		refuse  string // ExecArgv's error contains it; "" when there is none
	}{
		{name: "the default", want: []string{"HUSKY=0"}},
		{name: "the command's wins", req: []string{"HUSKY=1"}, want: []string{"HUSKY=1"}},
		{name: "the maker's wins", maker: []string{"HUSKY=2"}, want: []string{"HUSKY=2"}},
		{name: "a command cannot replace the maker's", maker: []string{"HUSKY=2"}, req: []string{"HUSKY=1"}, refuse: "sets HUSKY"},
		{name: "a place from an earlier release", earlier: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGit(t)
			root := resolvedTemp(t)
			app := filepath.Join(root, "app")
			huskyRepo(t, g, app)
			m := makerIn(t, g, root, newFakeDocker())
			m.o.Env = tc.maker
			req := makeRequest(app)
			req.Mode = agentworkspace.ModeRW
			made, err := m.Make(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.earlier {
				dir := onlyPlace(t, filepath.Join(root, "state"))
				if err := UpdateManifest(dir, func(mf *Manifest) { mf.RW.Husky = nil }); err != nil {
					t.Fatal(err)
				}
			}
			argv, err := m.ExecArgv(context.Background(), made.ID, ExecRequest{Argv: []string{"true"}, Env: tc.req})
			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
					t.Errorf("ExecArgv = %v, want an error containing %q", err, tc.refuse)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := huskyEntries(argv); !slices.Equal(got, tc.want) {
				t.Errorf("HUSKY entries = %q, want %q (argv %q)", got, tc.want, argv)
			}
		})
	}
}
