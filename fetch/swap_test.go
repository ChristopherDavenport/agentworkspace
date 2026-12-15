package fetch

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// swapProject is a project with go.mod and go.sum, opened as an os.Root.
func swapProject(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"go.mod": "module x\n", "go.sum": "old\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

// swapRequest starts from go.mod and go.sum.
func swapRequest() Request {
	return Request{
		Commands: [][]string{{"true"}},
		Hosts:    []string{"proxy.golang.org"},
		Start:    []string{"go.mod", "go.sum"},
	}
}

// prepareWithin runs Prepare into work, and fails the test rather than hang when
// it does not return in time.
func prepareWithin(t *testing.T, root *os.Root, req Request, opt Options, work string) (*Prepared, error) {
	t.Helper()
	type result struct {
		p   *Prepared
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := Prepare(root, req, nil, work, opt)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		return r.p, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("Prepare did not return: it blocked on a file swapped in after the walk")
	}
	return nil, nil
}

// mkWorkDir makes a new empty work directory for Prepare.
func mkWorkDir(t *testing.T) string {
	t.Helper()
	w := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(w, 0o700); err != nil {
		t.Fatal(err)
	}
	return w
}

// assertNoSecret fails when a file under dir holds the secret the test planted
// outside the project.
func assertNoSecret(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "SECRET") {
			t.Errorf("%s holds the content of a file outside the project", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestPrepareRefusesALinkSwappedInAfterTheWalk tests that a file the walk saw
// as regular, swapped for a link to a file outside the project before the copy,
// is refused and its target is not copied.
func TestPrepareRefusesALinkSwappedInAfterTheWalk(t *testing.T) {
	dir, root := swapProject(t)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The hook runs on Prepare's goroutine, so it reports with Error, not Fatal.
	copyHook = func(rel string) {
		if rel == "go.sum" {
			if err := os.Remove(filepath.Join(dir, rel)); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, rel)); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { copyHook = nil })
	work := mkWorkDir(t)
	if _, err := prepareWithin(t, root, swapRequest(), Options{}, work); err == nil {
		t.Fatal("Prepare copied a file swapped for a link after the walk")
	}
	assertNoSecret(t, work)
}

// TestPrepareSkipsAMountPointOfAnotherDevice tests the walk's rule for a
// directory on another device than the project: it is not entered, and it is
// named as skipped. The device is the test's, since a test cannot mount.
func TestPrepareSkipsAMountPointOfAnotherDevice(t *testing.T) {
	dir, root := swapProject(t)
	for _, d := range []string{"mnt", "sub"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, d, "package.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deviceHook = func(rel string, _ fs.FileInfo) (uint64, bool) {
		if rel == "mnt" {
			return 2, true
		}
		return 1, true
	}
	t.Cleanup(func() { deviceHook = nil })
	req := swapRequest()
	req.Start = []string{"go.mod", "go.sum", "**/package.json"}
	p, err := prepareWithin(t, root, req, Options{}, mkWorkDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Files["mnt/package.json"]; ok {
		t.Error("the walk entered a mount point of another device")
	}
	if _, ok := p.Files["sub/package.json"]; !ok {
		t.Error("the walk did not enter a directory on the project's device")
	}
	found := false
	for _, s := range p.Skipped {
		if s.Path == "mnt" && strings.Contains(s.Why, "mount point") {
			found = true
		}
	}
	if !found {
		t.Errorf("Skipped = %+v; want mnt named as a mount point", p.Skipped)
	}
}
