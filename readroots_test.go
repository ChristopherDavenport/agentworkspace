package agentworkspace_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/workspacetest"
)

func TestLocalKeepsTheReadRootTables(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workspacetest.RunReadRoots(t, workspacetest.ReadRootBackend{
		Name: "local",
		Open: func(t *testing.T, dir string, roots ...string) agentworkspace.Workspace {
			l, err := agentworkspace.NewLocal(dir, nil, agentworkspace.WithReadRoots(roots...))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { l.Close() })
			return l
		},
	})
}

// NewLocal refuses a read root it could not serve, or one that would
// open the user's secrets, home or the workspace itself to reading.
func TestNewLocalRefusesAReadRoot(t *testing.T) {
	work, root, outside := workspacetest.ReadRootLayout(t)
	base := filepath.Dir(work)
	home := filepath.Join(base, "home")
	for _, d := range []string{filepath.Join(home, "go", "pkg", "mod"), filepath.Join(home, ".ssh"), filepath.Join(work, "sub"), filepath.Join(base, "followed", "in")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(base, "keys")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	followed := filepath.Join(base, "followed")
	for name, c := range map[string]struct {
		dir  string
		want string
	}{
		"relative":          {"root", "absolute"},
		"missing":           {filepath.Join(base, "nope"), "no such file"},
		"a file":            {filepath.Join(outside, "secret.txt"), "not a directory"},
		"the fs root":       {"/", "file system's root"},
		"home":              {home, "home"},
		"above home":        {base, "home"},
		"home, unclean":     {home + "/go/..", "home"},
		"the workspace":     {work, "workspace"},
		"inside workspace":  {filepath.Join(work, "sub"), "workspace"},
		"ssh":               {filepath.Join(home, ".ssh"), ".ssh"},
		"a link to ssh":     {filepath.Join(base, "keys"), ".ssh"},
		"a followed dir":    {followed, "WithFollowLinks"},
		"inside a followed": {filepath.Join(followed, "in"), "WithFollowLinks"},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := agentworkspace.NewLocal(work, nil, agentworkspace.WithFollowLinks(followed), agentworkspace.WithReadRoots(root, c.dir))
			if err == nil {
				l.Close()
				t.Fatalf("NewLocal with read root %s: no error", c.dir)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("NewLocal with read root %s = %v; want it to say %q", c.dir, err, c.want)
			}
		})
	}
	t.Run("inside home", func(t *testing.T) {
		mod := filepath.Join(home, "go", "pkg", "mod")
		l, err := agentworkspace.NewLocal(work, nil, agentworkspace.WithReadRoots(mod, root, mod+"/"))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		if got := l.ReadRoots(); !slices.Equal(got, []string{mod, root}) {
			t.Errorf("ReadRoots = %q; want %q, %q once each", got, mod, root)
		}
		if got := agentworkspace.ReadRootsOf(l); !slices.Equal(got, l.ReadRoots()) {
			t.Errorf("ReadRootsOf = %q", got)
		}
	})
}

// A root spelled by a link reads by either spelling, ReadRoots names it
// as given, and Close releases it.
func TestAReadRootByALink(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	work, root, _ := workspacetest.ReadRootLayout(t)
	link := filepath.Join(filepath.Dir(work), "cache-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	l, err := agentworkspace.NewLocal(work, nil, agentworkspace.WithReadRoots(link))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.ReadRoots(); !slices.Equal(got, []string{link}) {
		t.Errorf("ReadRoots = %q; want %q", got, link)
	}
	for _, d := range []string{link, root} {
		fsys, err := l.ReadRootFS(d)
		if err != nil {
			t.Fatalf("ReadRootFS(%s): %v", d, err)
		}
		if _, err := fsys.Open("a.txt"); err != nil {
			t.Errorf("open a.txt under %s: %v", d, err)
		}
	}
	fsys, _ := l.ReadRootFS(link)
	l.Close()
	if f, err := fsys.Open("a.txt"); err == nil {
		f.Close()
		t.Error("a read root read after Close")
	}
	if got := agentworkspace.ReadRootsOf(nil); got != nil {
		t.Errorf("ReadRootsOf(nil) = %q", got)
	}
}
