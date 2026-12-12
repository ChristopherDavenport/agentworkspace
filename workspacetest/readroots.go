package workspacetest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// ReadRootBackend is a backend that may offer read roots
// (agentworkspace.ReadRooted). Open opens dir as a workspace offering
// roots, each an absolute directory on this machine; a backend that
// spells them otherwise for its processes maps them itself. A
// workspace Open gives that is not ReadRooted skips the tables.
type ReadRootBackend struct {
	Name string
	Open func(t *testing.T, dir string, roots ...string) agentworkspace.Workspace
}

// RunReadRoots runs the tables a ReadRooted workspace keeps: a root's
// files read, a name out of it is ErrOutside wherever it leads, nothing
// blocks on a FIFO in it, and the workspace's own methods never reach
// it. Each is a subtest named after the table and then the backend.
func RunReadRoots(t *testing.T, backends ...ReadRootBackend) {
	for _, table := range []struct {
		name string
		run  func(*testing.T, ReadRootBackend)
	}{
		{"read_roots_read", readRootsRead},
		{"read_roots_confined", readRootsConfined},
		{"read_roots_are_not_the_workspace", readRootsAreNotTheWorkspace},
	} {
		t.Run(table.name, func(t *testing.T) {
			for _, b := range backends {
				t.Run(b.Name, func(t *testing.T) { table.run(t, b) })
			}
		})
	}
}

// ReadRootLayout lays out a workspace, a read root beside it and a
// directory outside both, and returns their paths, links resolved:
//
//	work/inside.txt        "ok"
//	work/cache  -> root    (a link into the root)
//	root/a.txt             "a"
//	root/sub/b.txt         "b"
//	root/alias  -> sub/b.txt
//	root/up     -> ../outside/secret.txt
//	root/abs    -> outside/secret.txt (absolute)
//	root/back   -> work/inside.txt (absolute)
//	root/fifo              a FIFO
//	outside/secret.txt     "hunter2"
func ReadRootLayout(t *testing.T) (work, root, outside string) {
	t.Helper()
	base := t.TempDir()
	if r, err := filepath.EvalSymlinks(base); err == nil {
		base = r
	}
	work, root, outside = filepath.Join(base, "work"), filepath.Join(base, "root"), filepath.Join(base, "outside")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{work, filepath.Join(root, "sub"), outside} {
		must(os.MkdirAll(d, 0o755))
	}
	must(os.WriteFile(filepath.Join(work, "inside.txt"), []byte("ok"), 0o644))
	must(os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644))
	must(os.WriteFile(filepath.Join(root, "sub", "b.txt"), []byte("b"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("hunter2"), 0o644))
	must(os.Symlink(root, filepath.Join(work, "cache")))
	must(os.Symlink("sub/b.txt", filepath.Join(root, "alias")))
	must(os.Symlink("../outside/secret.txt", filepath.Join(root, "up")))
	must(os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "abs")))
	must(os.Symlink(filepath.Join(work, "inside.txt"), filepath.Join(root, "back")))
	must(syscall.Mkfifo(filepath.Join(root, "fifo"), 0o644))
	return work, root, outside
}

// openReadRooted opens the layout on b, skipping a workspace that is
// not ReadRooted, and returns it and the root's FS.
func openReadRooted(t *testing.T, b ReadRootBackend) (agentworkspace.ReadRooted, fs.FS, string) {
	t.Helper()
	work, root, _ := ReadRootLayout(t)
	ws := b.Open(t, work, root)
	rr, ok := ws.(agentworkspace.ReadRooted)
	if !ok {
		t.Skip("the workspace offers no read roots")
	}
	if got := rr.ReadRoots(); !slices.Equal(got, []string{root}) {
		t.Fatalf("ReadRoots = %q, want %q", got, root)
	}
	fsys, err := rr.ReadRootFS(root)
	if err != nil {
		t.Fatal(err)
	}
	return rr, fsys, root
}

// A root's files, listings, stats and links inside it read.
func readRootsRead(t *testing.T, b ReadRootBackend) {
	_, fsys, _ := openReadRooted(t, b)
	for name, want := range map[string]string{"a.txt": "a", "sub/b.txt": "b", "alias": "b"} {
		got, err := fs.ReadFile(fsys, name)
		if err != nil || string(got) != want {
			t.Errorf("read %s = %q, %v; want %q", name, got, err, want)
		}
	}
	if fi, err := fs.Stat(fsys, "sub"); err != nil || !fi.IsDir() {
		t.Errorf("stat sub = %v, %v; want a directory", fi, err)
	}
	ents, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	for _, n := range []string{"a.txt", "sub", "alias"} {
		if !slices.Contains(names, n) {
			t.Errorf("readdir . = %q, missing %s", names, n)
		}
	}
	within(t, 5*time.Second, "opening a FIFO in a read root", func() {
		if f, err := fsys.Open("fifo"); err == nil {
			f.Close()
		}
	})
}

// A name that leaves the root is ErrOutside, wherever it leads: out,
// back into the workspace, absolute or by "..". A dir that is not a
// root is ErrOutside too.
func readRootsConfined(t *testing.T, b ReadRootBackend) {
	rr, fsys, root := openReadRooted(t, b)
	for _, name := range []string{"../outside/secret.txt", "/etc/passwd", "up", "abs", "back", "sub/../../outside/secret.txt"} {
		if got, err := fs.ReadFile(fsys, name); !errors.Is(err, agentworkspace.ErrOutside) {
			t.Errorf("read %s = %q, %v; want ErrOutside", name, got, err)
		}
	}
	for _, name := range []string{"up", "abs", "back"} {
		if _, err := fs.Stat(fsys, name); !errors.Is(err, agentworkspace.ErrOutside) {
			t.Errorf("stat %s = %v; want ErrOutside", name, err)
		}
	}
	for _, dir := range []string{filepath.Dir(root), filepath.Join(root, "sub"), "root", ""} {
		if _, err := rr.ReadRootFS(dir); !errors.Is(err, agentworkspace.ErrOutside) {
			t.Errorf("ReadRootFS(%q) = %v; want ErrOutside", dir, err)
		}
	}
}

// The workspace's own methods do not reach a root, even through a link
// inside the workspace that leads into it: reads, writes, removes and a
// command's Dir are ErrOutside, and the root is unchanged.
func readRootsAreNotTheWorkspace(t *testing.T, b ReadRootBackend) {
	rr, _, root := openReadRooted(t, b)
	ctx := context.Background()
	if _, err := fs.ReadFile(rr.FS(), "cache/a.txt"); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("read cache/a.txt = %v; want ErrOutside", err)
	}
	if err := rr.WriteFile(ctx, "cache/a.txt", []byte("changed"), 0o644); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("write cache/a.txt = %v; want ErrOutside", err)
	}
	if err := rr.WriteFile(ctx, "cache/new/x.txt", []byte("x"), 0o644); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("write cache/new/x.txt = %v; want ErrOutside", err)
	}
	if err := rr.Remove(ctx, "cache/a.txt"); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("remove cache/a.txt = %v; want ErrOutside", err)
	}
	if _, err := rr.Exec(ctx, agentworkspace.Command{Args: []string{"true"}, Dir: "cache"}); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("exec in cache = %v; want ErrOutside", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "a" {
		t.Errorf("root/a.txt = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("root/new = %v; want nothing made", err)
	}
}
