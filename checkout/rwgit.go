package checkout

// The place's own git directories, built on the host before the place
// starts. In rw mode a place mounts a git directory over each covered
// repository's .git, so the agent's git commands read and write that
// directory: it borrows the person's objects through alternates, keeps its
// own new objects and refs, and sees the person's uncommitted changes as
// modifications, since its index is built from HEAD here. The design is
// docs/checkout.md, "rw mode (planned)".
//
// Every function here runs before any place exists for the directories it
// builds, so no working tree or git directory that a place could already
// write is ever a host git's directory: host git runs in the person's
// repositories, and in the place's new directory, which only the host has
// written so far. Every host git call goes through the package's runner, with
// its safe environment.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// rwMaxInfoFile is the most bytes of the person's info/exclude, or of the
// global excludes file, that a place gets a copy of. A larger file is an
// error rather than a truncated copy, which would ignore other files.
const rwMaxInfoFile = 1 << 20

// PlaceGitDir is a git directory built for a place, and what the place needs
// of it.
type PlaceGitDir struct {
	// ID is the place id the start pins are named for.
	ID string
	// Person is the repository's working tree on the host: the person's
	// top level, or a submodule's.
	Person string
	// Dir is the git directory on the host, which the place mounts.
	Dir string
	// PlaceDir is where the place mounts Dir: Person/.git for the person's
	// own repository, Person/.git/modules/<name> for a submodule.
	PlaceDir string
	// Head is the commit HEAD names; StartOID is the same commit, pinned in
	// the person's repository.
	Head, StartOID string
	// Branch is the branch HEAD names, "" when detached.
	Branch string
	// Alternates are the host object directories the place must mount
	// read-only: the repository's own, then each one its alternates name.
	Alternates []string
}

// BuildPlaceGitDir builds the git directory of the person's repository at
// person, a working tree's top level whose .git is a directory, into dst,
// which must be an empty directory the place's state holds. The place mounts
// dst over person/.git. dst's HEAD names the person's HEAD (its branch, or a
// detached commit); its alternates name the person's object directories; its
// index is HEAD's tree, so the person's uncommitted changes show as
// modifications; its info/exclude and global excludes are copies, the global
// file named by its place path; and its config is written here, not copied,
// with the person's identity and core.filemode alone. The start commit is
// pinned in the person's repository under placeID's pin. An unborn HEAD is an
// error, as is a .git that is not a directory: a linked worktree takes
// AddPlaceWorktree and a submodule AddPlaceModule. On error dst is left empty
// and the pin is deleted.
func BuildPlaceGitDir(ctx context.Context, g *Git, person, dst, placeID string) (PlaceGitDir, error) {
	top, err := repoTop(ctx, g, person)
	if err != nil {
		return PlaceGitDir{}, err
	}
	dotGit := filepath.Join(top, ".git")
	if fi, err := os.Lstat(dotGit); err != nil || !fi.IsDir() {
		return PlaceGitDir{}, fmt.Errorf("checkout: %s has no .git directory: a linked worktree takes AddPlaceWorktree, a submodule AddPlaceModule", top)
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return PlaceGitDir{}, err
	}
	return buildGitDir(ctx, g, top, dst, dotGit, placeID)
}

// buildGitDir builds the git directory dst for the working tree work, which
// the place mounts at placeDir. dst must exist and be empty; on error it is
// left empty and the pin is deleted. The steps are the ones
// BuildPlaceGitDir describes.
func buildGitDir(ctx context.Context, g *Git, work, dst, placeDir, placeID string) (out PlaceGitDir, err error) {
	if err := checkID(placeID); err != nil {
		return PlaceGitDir{}, err
	}
	if err := requireEmpty(dst); err != nil {
		return PlaceGitDir{}, err
	}
	pinned := ""
	defer func() {
		if err == nil {
			return
		}
		if cerr := cleanupGitDir(ctx, g, work, dst, pinned); cerr != nil {
			err = errors.Join(err, cerr)
		}
		out = PlaceGitDir{}
	}()

	common, err := gitText(ctx, g, work, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return out, err
	}
	if _, err := gitText(ctx, g, work, "rev-parse", "-q", "--verify", "HEAD"); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return out, cerr
		}
		return out, fmt.Errorf("checkout: %s has no commit yet: rw needs a HEAD to start from", work)
	}
	branch, oid, err := headOf(ctx, g, work)
	if err != nil {
		return out, err
	}
	dirs, err := objectDirs(common)
	if err != nil {
		return out, err
	}

	// The layout git needs to read dst as a repository, then HEAD and the
	// alternates, which name the person's objects, so host git reads them.
	for _, sub := range []string{"objects/info", "refs/heads", "refs/tags", "info"} {
		if err := os.MkdirAll(filepath.Join(dst, filepath.FromSlash(sub)), 0o700); err != nil {
			return out, err
		}
	}
	if err := os.WriteFile(filepath.Join(dst, "objects", "info", "alternates"), []byte(strings.Join(dirs, "\n")+"\n"), 0o600); err != nil {
		return out, err
	}
	headText := oid + "\n"
	if branch != "" {
		headText = "ref: " + branch + "\n"
	}
	if err := os.WriteFile(filepath.Join(dst, "HEAD"), []byte(headText), 0o600); err != nil {
		return out, err
	}

	// The excludes: the person's info/exclude, and the global file, which
	// the place names by its place path.
	if _, err := copyInfoFile(filepath.Join(common, "info", "exclude"), filepath.Join(dst, "info", "exclude")); err != nil {
		return out, err
	}
	globalSrc, err := globalExcludes(ctx, g, work)
	if err != nil {
		return out, err
	}
	excludesFile := ""
	if globalSrc != "" {
		ok, err := copyInfoFile(globalSrc, filepath.Join(dst, "info", "exclude-global"))
		if err != nil {
			return out, err
		}
		if ok {
			excludesFile = filepath.Join(placeDir, "info", "exclude-global")
		}
	}

	if err := writePlaceConfig(ctx, g, work, dst, excludesFile); err != nil {
		return out, err
	}

	// The branch HEAD names, in dst, so HEAD resolves; then the index from HEAD.
	if branch != "" {
		if _, err := gitText(ctx, g, work, "--git-dir="+dst, "update-ref", branch, oid); err != nil {
			return out, err
		}
	}
	if _, err := gitText(ctx, g, work, "--git-dir="+dst, "--work-tree="+work, "read-tree", "HEAD"); err != nil {
		return out, err
	}

	// The start commit, pinned in the person's repository, where the person's
	// own gc keeps it while the place runs.
	pin := pinRefs(placeID, dst)[0]
	if _, err := gitText(ctx, g, work, "update-ref", pin, oid); err != nil {
		return out, err
	}
	pinned = pin

	return PlaceGitDir{
		ID:         placeID,
		Person:     work,
		Dir:        dst,
		PlaceDir:   placeDir,
		Head:       oid,
		StartOID:   oid,
		Branch:     strings.TrimPrefix(branch, "refs/heads/"),
		Alternates: dirs,
	}, nil
}

// writePlaceConfig writes dst's config from nothing: the repository's format,
// bare=false, hooks and fsmonitor off, the person's core.filemode and identity
// when set, and excludesFile when it is not "". Nothing else of the person's
// configuration is copied.
func writePlaceConfig(ctx context.Context, g *Git, work, dst, excludesFile string) error {
	pairs := [][2]string{
		{"core.repositoryformatversion", "0"},
		{"core.bare", "false"},
	}
	filemode, ok, err := configGet(ctx, g, work, "core.filemode")
	if err != nil {
		return err
	}
	if ok {
		pairs = append(pairs, [2]string{"core.filemode", filemode})
	}
	pairs = append(pairs,
		[2]string{"core.hooksPath", "/dev/null"},
		[2]string{"core.fsmonitor", "false"},
	)
	if excludesFile != "" {
		pairs = append(pairs, [2]string{"core.excludesFile", excludesFile})
	}
	for _, key := range []string{"user.name", "user.email"} {
		v, ok, err := configGet(ctx, g, work, key)
		if err != nil {
			return err
		}
		if ok {
			pairs = append(pairs, [2]string{key, v})
		}
	}
	cfg := filepath.Join(dst, "config")
	for _, kv := range pairs {
		if _, err := g.Run(ctx, work, "config", "--file", cfg, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// globalExcludes is the person's global excludes file: core.excludesFile as
// their effective configuration gives it, or the default git reads when it is
// unset. "" when there is none.
func globalExcludes(ctx context.Context, g *Git, work string) (string, error) {
	p, ok, err := configGet(ctx, g, work, "core.excludesFile", "--type=path")
	if err != nil {
		return "", err
	}
	if ok {
		return p, nil
	}
	return defaultExcludes(g.Env), nil
}

// copyInfoFile copies the regular file src to dst when src exists, and reports
// whether it did. A src over rwMaxInfoFile bytes is an error.
func copyInfoFile(src, dst string) (bool, error) {
	fi, err := os.Stat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("checkout: %s is not a regular file", src)
	}
	if fi.Size() > rwMaxInfoFile {
		return false, fmt.Errorf("checkout: %s is %d bytes, over %d: a copy cut short would ignore other files", src, fi.Size(), rwMaxInfoFile)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return false, err
	}
	if err := copyFile(src, dst, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// requireEmpty is nil when dir exists and holds nothing.
func requireEmpty(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("checkout: the place's git directory %s: %w", dir, err)
	}
	if len(ents) > 0 {
		return fmt.Errorf("checkout: the place's git directory %s is not empty", dir)
	}
	return nil
}

// cleanupGitDir undoes a failed buildGitDir: it deletes the pin pinned, when
// one was made, and empties dst, which the caller made or holds empty.
func cleanupGitDir(ctx context.Context, g *Git, work, dst, pinned string) error {
	var errs []error
	if pinned != "" {
		if _, err := gitText(context.WithoutCancel(ctx), g, work, "update-ref", "-d", pinned); err != nil {
			errs = append(errs, err)
		}
	}
	ents, err := os.ReadDir(dst)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, e := range ents {
		if err := os.RemoveAll(filepath.Join(dst, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
