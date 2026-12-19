package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// pinDir is the directory under a place's state directory that holds the pin
// repositories, one bare repository for each cloned repository. The design is
// docs/derive.md, "The pin".
const pinDir = "pin"

// pinRef is the ref of a pin repository that names the commit of the
// repository's start tree.
const pinRef = "refs/pin/start"

// pinIdentity is the author and committer of a pin commit, with a fixed date,
// so the commit's oid depends on the start tree alone.
var pinIdentity = []string{
	"GIT_AUTHOR_NAME=agentworkspace",
	"GIT_AUTHOR_EMAIL=agentworkspace@localhost",
	"GIT_AUTHOR_DATE=@0 +0000",
	"GIT_COMMITTER_NAME=agentworkspace",
	"GIT_COMMITTER_EMAIL=agentworkspace@localhost",
	"GIT_COMMITTER_DATE=@0 +0000",
}

// pinPathOf is the pin repository of the clone in cloneDir, in the place's
// state directory placeDir: pin/<the clone's directory name>.git.
func pinPathOf(placeDir, cloneDir string) string {
	return filepath.Join(placeDir, pinDir, filepath.Base(cloneDir)+".git")
}

// makePin makes the pin repository at dest for the clone rc describes: a bare
// repository with an empty template whose alternates name the person's object
// directories, as the clone's did before it started, and whose refs/pin/start
// is a commit of rc.StartTree with no parent. The commit is made in the clone,
// which holds the objects of the untracked files, and fetched from it with the
// objects checked as they cross. Afterwards the pin repository holds every
// object of the start tree that the person's repository does not, and only the
// host writes it.
//
// Host git runs in the clone here. That is allowed because the place has not
// started: its container is made after this call, and nothing else writes the
// clone yet. The clone's alternates are put at the host's object directories
// for the call and back afterwards.
func makePin(ctx context.Context, g *Git, dest string, rc ManifestRepo) error {
	if rc.Clone == "" || rc.StartTree == "" {
		return fmt.Errorf("checkout: pin of %s: the repository has no clone and start tree", rc.Path)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return fmt.Errorf("checkout: pin of %s: %w", rc.Path, err)
	}
	if _, err := g.Run(ctx, filepath.Dir(dest), "init", "--bare", "--quiet", "--template=", dest); err != nil {
		return fmt.Errorf("checkout: pin of %s: %w", rc.Path, err)
	}
	alt := filepath.Join(dest, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(strings.Join(rc.Objects, "\n")+"\n"), 0o600); err != nil {
		return fmt.Errorf("checkout: pin of %s: %w", rc.Path, err)
	}
	err := WithHostObjects(rc.Clone, rc.Objects, func() error {
		out, err := g.RunWith(ctx, rc.Clone, pinIdentity, "-c", "commit.gpgsign=false", "commit-tree", rc.StartTree, "-m", "start")
		if err != nil {
			return err
		}
		commit := strings.TrimSpace(string(out))
		if !oidPattern.MatchString(commit) {
			return fmt.Errorf("commit-tree gave %q, not an oid", commit)
		}
		// The commit has no ref in the clone, so the clone's upload-pack is told to
		// serve it by its id; the setting reaches it through the environment of
		// this call alone.
		_, err = g.Run(ctx, dest,
			"-c", "fetch.fsckObjects=true",
			"-c", "transfer.fsckObjects=true",
			"-c", "gc.auto=0", "-c", "maintenance.auto=false",
			"-c", "uploadpack.allowAnySHA1InWant=true",
			"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no",
			rc.Clone, "+"+commit+":"+pinRef)
		return err
	})
	if err != nil {
		return fmt.Errorf("checkout: pin of %s: %w", rc.Path, err)
	}
	return nil
}

// pinTree is the tree of the pin repository at dest: the repository's start
// tree, as the manifest records it.
func pinTree(ctx context.Context, g *Git, dest string) (string, error) {
	out, err := g.Run(ctx, dest, "rev-parse", "--verify", "--quiet", pinRef+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("checkout: the pin repository %s has no %s: %w", dest, pinRef, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Modes of a tree entry as git writes them.
const (
	modeTree    = "040000"
	modeSymlink = "120000"
)

// pinPath reads the entry at path in the pin's start tree, in the pin
// repository at dest alone. ok is false when the tree has no entry there. For a
// file, content is its bytes and mode its git mode (100644 or 100755); for a
// symbolic link, content is the link's target and mode is 120000. A directory
// is mode 040000 and a gitlink 160000, each with no content: the entry is
// reported as what it is, never read as a file. path must be local and clean.
func pinPath(ctx context.Context, g *Git, dest, path string) (content []byte, mode string, ok bool, err error) {
	if path == "" || !filepath.IsLocal(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return nil, "", false, fmt.Errorf("checkout: pin path %q is not a local, clean path", path)
	}
	out, err := g.Run(ctx, dest, "ls-tree", "-z", pinRef, "--", filepath.ToSlash(path))
	if err != nil {
		return nil, "", false, fmt.Errorf("checkout: read %q from the pin: %w", path, err)
	}
	rec, _, _ := strings.Cut(string(out), "\x00")
	if rec == "" {
		return nil, "", false, nil
	}
	meta, name, found := strings.Cut(rec, "\t")
	f := strings.Fields(meta)
	if !found || len(f) != 3 || name != filepath.ToSlash(path) {
		return nil, "", false, fmt.Errorf("checkout: read %q from the pin: ls-tree gave %q", path, rec)
	}
	mode, typ, oid := f[0], f[1], f[2]
	if typ != "blob" {
		return nil, mode, true, nil
	}
	data, err := g.Run(ctx, dest, "cat-file", "blob", oid)
	if err != nil {
		return nil, "", false, errors.Join(fmt.Errorf("checkout: read %q from the pin", path), err)
	}
	return data, mode, true, nil
}
