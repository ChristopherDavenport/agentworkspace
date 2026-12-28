package agentworkspace_test

import (
	"io/fs"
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
	for _, d := range []string{filepath.Join(home, "go", "pkg", "mod"), filepath.Join(home, ".ssh"), filepath.Join(work, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(base, "keys")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for name, c := range map[string]struct {
		dir  string
		want string
	}{
		"relative":         {"root", "absolute"},
		"missing":          {filepath.Join(base, "nope"), "no such file"},
		"a file":           {filepath.Join(outside, "secret.txt"), "not a directory"},
		"the fs root":      {"/", "file system's root"},
		"home":             {home, "home"},
		"above home":       {base, "home"},
		"home, unclean":    {home + "/go/..", "home"},
		"the workspace":    {work, "workspace"},
		"inside workspace": {filepath.Join(work, "sub"), "workspace"},
		"ssh":              {filepath.Join(home, ".ssh"), ".ssh"},
		"a link to ssh":    {filepath.Join(base, "keys"), ".ssh"},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := agentworkspace.NewLocal(work, nil, agentworkspace.WithReadRoots(root, c.dir))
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

// A read root may be a followed dir, above one or inside one. By its own
// path a file there is read and never written; by the name of a link in
// the workspace it is both; and what no link leads to is only read.
func TestAReadRootOverAFollowedDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, clones := filepath.Join(base, "work"), filepath.Join(base, "clones")
	for _, d := range []string{work, filepath.Join(clones, "a"), filepath.Join(clones, "b")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(clones, r, "x.txt"), []byte(r), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(clones, "a"), filepath.Join(work, "a")); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ follow, read string }{
		"the same dir": {clones, clones},
		"above it":     {filepath.Join(clones, "a"), clones},
		"inside it":    {clones, filepath.Join(clones, "b")},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := agentworkspace.NewLocal(work, nil, agentworkspace.WithFollowLinks(c.follow), agentworkspace.WithReadRoots(c.read))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			roots, err := l.ReadRootFS(c.read)
			if err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(c.read, filepath.Join(clones, "b", "x.txt"))
			if b, err := fs.ReadFile(roots, rel); err != nil || string(b) != "b" {
				t.Errorf("read b by its path = %q, %v", b, err)
			}
			if err := l.WriteFile(t.Context(), "a/x.txt", []byte("a"), 0o644); err != nil {
				t.Errorf("write through the link: %v", err)
			}
			for _, name := range []string{filepath.Join(clones, "b", "x.txt"), filepath.Join(clones, "a", "x.txt"), "../clones/b/x.txt", "a/../../clones/b/x.txt"} {
				if err := l.WriteFile(t.Context(), name, []byte("no"), 0o644); err == nil {
					t.Errorf("write %s: no error", name)
				}
			}
			if b, _ := os.ReadFile(filepath.Join(clones, "b", "x.txt")); string(b) != "b" {
				t.Errorf("b was changed to %q", b)
			}
		})
	}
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
