package agentworkspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// followed lays out a workspace beside a directory its links may lead
// into (allowed) and one they may not (outside), and opens it with
// allowed followed.
//
//	work/inside.txt            "ok"
//	work/vendor   -> allowed   (absolute)
//	work/rel      -> ../allowed
//	work/file     -> allowed/a.txt
//	work/out      -> outside
//	work/dotdot   -> ../allowed/../outside
//	work/alias    -> other (a link to allowed, as WithFollowLinks names it)
//	allowed/a.txt              "allowed"
//	allowed/sub/up   -> ../../outside
//	allowed/escape   -> outside (absolute)
//	allowed/escrel   -> ../outside
//	allowed/back     -> work (absolute)
//	allowed/backrel  -> ../work/inside.txt
//	allowed/sub/self -> ../sub
//	allowed/sub/parent -> ../a.txt
//	allowed/loop1 <-> allowed/loop2
//	outside/secret.txt         "hunter2"
func followed(t *testing.T) (l *Local, base string) {
	t.Helper()
	base = t.TempDir()
	if r, err := filepath.EvalSymlinks(base); err == nil {
		base = r
	}
	work, allowed, outside := filepath.Join(base, "work"), filepath.Join(base, "allowed"), filepath.Join(base, "outside")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{work, filepath.Join(allowed, "sub"), outside} {
		must(os.MkdirAll(d, 0o755))
	}
	must(os.WriteFile(filepath.Join(work, "inside.txt"), []byte("ok"), 0o644))
	must(os.WriteFile(filepath.Join(allowed, "a.txt"), []byte("allowed"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("hunter2"), 0o644))
	for link, target := range map[string]string{
		"work/vendor":        allowed,
		"work/rel":           "../allowed",
		"work/file":          filepath.Join(allowed, "a.txt"),
		"work/out":           outside,
		"work/dotdot":        "../allowed/../outside/secret.txt",
		"work/alias":         filepath.Join(base, "other"),
		"other":              allowed,
		"allowed/sub/up":     "../../outside",
		"allowed/escape":     outside,
		"allowed/escrel":     "../outside",
		"allowed/back":       work,
		"allowed/backrel":    "../work/inside.txt",
		"allowed/loop1":      "loop2",
		"allowed/loop2":      "loop1",
		"allowed/sub/self":   "../sub",
		"allowed/sub/parent": "../a.txt",
	} {
		must(os.Symlink(target, filepath.Join(base, link)))
	}
	l, err := NewLocal(work, []string{"PATH=" + os.Getenv("PATH")}, WithFollowLinks(filepath.Join(base, "other")+"/"))
	must(err)
	t.Cleanup(func() { l.Close() })
	return l, base
}

// A link inside the workspace that leads into a followed dir is read,
// listed, stat'ed, written and removed through, as though the dir were
// in the workspace, and used as a command's Dir.
func TestALinkIntoAFollowedDirIsFollowed(t *testing.T) {
	l, base := followed(t)
	ctx := context.Background()
	for _, name := range []string{"vendor/a.txt", "rel/a.txt", "file", "alias/a.txt", "vendor/sub/parent", "vendor/sub/self/parent"} {
		if b, err := fs.ReadFile(l.FS(), name); err != nil || string(b) != "allowed" {
			t.Errorf("read %s = %q, %v", name, b, err)
		}
	}
	if fi, err := fs.Stat(l.FS(), "vendor"); err != nil || !fi.IsDir() {
		t.Errorf("stat vendor = %v, %v", fi, err)
	}
	if fi, err := fs.Stat(l.FS(), "rel/a.txt"); err != nil || fi.Size() != int64(len("allowed")) {
		t.Errorf("stat rel/a.txt = %v, %v", fi, err)
	}
	if fi, err := l.FS().(localFS).Lstat("vendor/escape"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("lstat vendor/escape = %v, %v", fi, err)
	}
	if target, err := l.FS().(fs.ReadLinkFS).ReadLink("vendor/loop1"); err != nil || target != "loop2" {
		t.Errorf("readlink vendor/loop1 = %q, %v", target, err)
	}
	ents, err := fs.ReadDir(l.FS(), "rel")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !slices.Contains(names, "a.txt") || !slices.Contains(names, "sub") {
		t.Errorf("readdir rel = %q", names)
	}

	if err := l.WriteFile(ctx, "vendor/new/deep/x.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(base, "allowed/new/deep/x.txt")); err != nil || string(b) != "x" {
		t.Errorf("the write through vendor landed as %q, %v", b, err)
	}
	if err := l.WriteFile(ctx, "file", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "allowed/a.txt")); string(b) != "changed" {
		t.Errorf("the write through file landed as %q", b)
	}
	if err := l.Remove(ctx, "rel/new/deep/x.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "allowed/new/deep/x.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the remove through rel left it: %v", err)
	}

	out, err := l.Exec(ctx, Command{Args: []string{"/bin/sh", "-c", "cat a.txt"}, Dir: "vendor"})
	if err != nil || string(out.Stdout) != "changed" {
		t.Errorf("exec in vendor = %+v, %v", out, err)
	}
}

// A link that leads out but not into a followed dir is ErrOutside
// still, whether it starts in the workspace or in the followed dir, or
// climbs out of the followed dir with "..": nothing outside is read or
// changed.
func TestALinkElsewhereIsStillOutside(t *testing.T) {
	l, base := followed(t)
	ctx := context.Background()
	for _, name := range []string{
		"out/secret.txt",
		"dotdot/secret.txt",
		"vendor/escape/secret.txt",
		"vendor/escrel/secret.txt",
		"vendor/sub/up/secret.txt",
		"rel/escrel/secret.txt",
	} {
		for op, err := range map[string]error{
			"read":    func() error { _, err := fs.ReadFile(l.FS(), name); return err }(),
			"stat":    func() error { _, err := fs.Stat(l.FS(), name); return err }(),
			"lstat":   func() error { _, err := l.FS().(localFS).Lstat(name); return err }(),
			"readdir": func() error { _, err := fs.ReadDir(l.FS(), parentOf(name)); return err }(),
			"write":   l.WriteFile(ctx, name, []byte("x"), 0o644),
			"remove":  l.Remove(ctx, name),
			"exec": func() error {
				_, err := l.Exec(ctx, Command{Args: []string{"/bin/true"}, Dir: parentOf(name)})
				return err
			}(),
		} {
			if !errors.Is(err, ErrOutside) {
				t.Errorf("%s %s: err = %v, want ErrOutside", op, name, err)
			}
		}
	}
	if b, _ := os.ReadFile(filepath.Join(base, "outside/secret.txt")); string(b) != "hunter2" {
		t.Errorf("the secret was changed to %q", b)
	}
}

// parentOf is the directory a name's last element is in, or the name
// when it has one element.
func parentOf(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[:i]
	}
	return name
}

// A link from a followed dir back into the workspace is followed, and
// a loop of links ends in an error.
func TestALinkBackIntoTheWorkspace(t *testing.T) {
	l, _ := followed(t)
	for _, name := range []string{"vendor/back/inside.txt", "vendor/backrel", "rel/back/vendor/backrel"} {
		if b, err := fs.ReadFile(l.FS(), name); err != nil || string(b) != "ok" {
			t.Errorf("read %s = %q, %v", name, b, err)
		}
	}
	if _, err := fs.ReadFile(l.FS(), "vendor/loop1"); err == nil || errors.Is(err, ErrOutside) {
		t.Errorf("a loop of links: err = %v, want an error not ErrOutside", err)
	}
}

// Without WithFollowLinks, a link into the same dir is ErrOutside.
func TestWithoutFollowLinksALinkOutIsOutside(t *testing.T) {
	l, base := followed(t)
	plain, err := NewLocal(l.Root(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if plain.FollowLinks() != nil {
		t.Errorf("FollowLinks = %q, want nil", plain.FollowLinks())
	}
	if _, err := fs.ReadFile(plain.FS(), "vendor/a.txt"); !errors.Is(err, ErrOutside) {
		t.Errorf("err = %v, want ErrOutside", err)
	}
	if got := l.FollowLinks(); !slices.Equal(got, []string{filepath.Join(base, "other")}) {
		t.Errorf("FollowLinks = %q", got)
	}
}

// NewLocal refuses a followed dir that is relative, missing or not a
// directory.
func TestWithFollowLinksRefusesABadDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	os.WriteFile(file, nil, 0o644)
	for name, d := range map[string]string{
		"relative":        "some/dir",
		"missing":         filepath.Join(dir, "missing"),
		"not a directory": file,
	} {
		if l, err := NewLocal(dir, nil, WithFollowLinks(d)); err == nil {
			l.Close()
			t.Errorf("%s: NewLocal took %q", name, d)
		}
	}
}

// A walk enters a link of the workspace proper into a followed dir, and
// no other: not one met past such a link, one to a directory of the
// workspace's own, a file, or the workspace itself or above it.
func TestFollowsDir(t *testing.T) {
	l, base := followed(t)
	for _, d := range []string{"work/real/deep", "allowed/other"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"work/real/link": "../../allowed/sub",
		"work/within":    "real",
		"work/gone":      filepath.Join(base, "allowed/missing"),
		"work/round":     filepath.Join(base, "allowed/back"),
		"allowed/sib":    "other",
	} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]bool{
		"vendor": true, "rel": true, "alias": true, "real/link": true,
		".": false, "": false, "../allowed": false, "real": false, "real/deep": false,
		"file": false, "inside.txt": false, "gone": false, "missing": false,
		"out": false, "dotdot": false, "round": false, "within": false,
		"vendor/sub": false, "vendor/sib": false, "vendor/sub/self": false, "vendor/back": false,
		"within/link": false,
	} {
		if got := FollowsDir(l.FS(), name); got != want {
			t.Errorf("FollowsDir(%q) = %v, want %v", name, got, want)
		}
	}
	if FollowsDir(os.DirFS(l.Root()), "vendor") {
		t.Error("an FS that is no DirFollower follows a link")
	}

	// A followed dir that holds the workspace: a link to it, or to what is
	// between the two, is not entered, and one beside the workspace is.
	above, err := NewLocal(l.Root(), nil, WithFollowLinks(base))
	if err != nil {
		t.Fatal(err)
	}
	defer above.Close()
	if err := os.Symlink(base, filepath.Join(base, "work/all")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"all": false, "vendor": true, "within": false} {
		if got := FollowsDir(above.FS(), name); got != want {
			t.Errorf("with the parent followed, FollowsDir(%q) = %v, want %v", name, got, want)
		}
	}
}
