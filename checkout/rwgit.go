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

// FinishForPlace makes dst's alternates name the place's paths: each of the
// object directories objects, which dst borrows, is written as places gives it
// (the ObjectsMount slot the place mounts it at). It is the last host step
// before a place starts. After it, dst names paths only the place sees, so host
// git must not run over dst again. A directory objects names that places does
// not give a path is an error, and nothing is written. Callers give each git
// directory of a place (the owner's, and each submodule's under modules/) its
// own call with the same places.
func FinishForPlace(dst string, objects []string, places map[string]string) error {
	paths := make([]string, 0, len(objects))
	for _, o := range objects {
		p, ok := places[o]
		if !ok {
			return fmt.Errorf("checkout: the place's git directory %s borrows %s, which the place does not mount", dst, o)
		}
		paths = append(paths, p)
	}
	return os.WriteFile(filepath.Join(dst, "objects", "info", "alternates"), []byte(strings.Join(paths, "\n")+"\n"), 0o600)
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

// AddPlaceWorktree adds the git directory of the person's linked worktree at
// wtPath, whose .git file gitFileContent is (what the plan read), to pg: the
// directory dst/worktrees/<name>, with the worktree's HEAD as the person's
// records it, commondir "../..", gitdir pointing at the worktree's .git file,
// and an index read from that HEAD. A branch HEAD names is set in dst to the
// person's commit, since the place's refs are the person's shared ones. The
// commit is pinned under the worktree's own pin key in the person's
// repository. It returns the .git file to mount over wtPath: "gitdir:" the
// place path of the worktree's directory, which is pg.PlaceDir/worktrees/<name>.
// Nothing runs in the worktree or in dst that the place could write: host git
// reads the person's repository and writes dst before the place starts. On
// error the worktree's directory and pin are removed; refs it set in dst stay,
// so a caller discards the place's git directory when this fails.
func AddPlaceWorktree(ctx context.Context, g *Git, pg PlaceGitDir, wtPath, name, gitFileContent string) (generated string, err error) {
	if err := checkID(pg.ID); err != nil {
		return "", err
	}
	if err := checkElement("the worktree's name", name); err != nil {
		return "", err
	}
	wt, err := filepath.Abs(wtPath)
	if err != nil {
		return "", err
	}
	if err := sameGitFile(filepath.Join(wt, ".git"), gitFileContent); err != nil {
		return "", err
	}
	want := filepath.Join(pg.Person, ".git", "worktrees", name)
	target, err := gitFileTarget(gitFileContent, wt)
	if err != nil {
		return "", err
	}
	if target != want || !rwIsDir(want) {
		return "", fmt.Errorf("checkout: the .git file of %s does not name the person's worktree directory %s", wt, want)
	}
	wd := filepath.Join(pg.Dir, "worktrees", name)
	if _, err := os.Lstat(wd); err == nil {
		return "", fmt.Errorf("checkout: %s already exists", wd)
	}

	// What the worktree's HEAD names, in the person's repository.
	head, err := os.ReadFile(filepath.Join(want, "HEAD"))
	if err != nil {
		return "", err
	}
	headText := strings.TrimSpace(string(head))
	ref := ""
	var named string
	switch {
	case strings.HasPrefix(headText, "ref: refs/heads/"):
		ref = strings.TrimPrefix(headText, "ref: ")
		named = ref
	case isOID(headText):
		named = headText
	default:
		return "", fmt.Errorf("checkout: the HEAD of %s is neither a branch nor a commit", wt)
	}
	oid, err := gitText(ctx, g, pg.Person, "rev-parse", "-q", "--verify", named+"^{commit}")
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
		return "", fmt.Errorf("checkout: %s has no commit yet", wt)
	}

	if err := os.MkdirAll(filepath.Join(pg.Dir, "worktrees"), 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(wd, 0o700); err != nil {
		return "", err
	}
	pin := ""
	defer func() {
		if err == nil {
			return
		}
		errs := []error{err}
		if rerr := os.RemoveAll(wd); rerr != nil {
			errs = append(errs, rerr)
		}
		if pin != "" {
			if _, uerr := gitText(context.WithoutCancel(ctx), g, pg.Person, "update-ref", "-d", pin); uerr != nil {
				errs = append(errs, uerr)
			}
		}
		generated, err = "", errors.Join(errs...)
	}()

	if ref != "" {
		if _, err := gitText(ctx, g, pg.Person, "--git-dir="+pg.Dir, "update-ref", ref, oid); err != nil {
			return "", err
		}
	}
	files := map[string]string{
		"HEAD":      headText + "\n",
		"commondir": "../..\n",
		"gitdir":    wt + "/.git\n",
	}
	for f, content := range files {
		if err := os.WriteFile(filepath.Join(wd, f), []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	if _, err := gitText(ctx, g, pg.Person, "--git-dir="+wd, "--work-tree="+wt, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	p := pinRefs(pg.ID, filepath.Join(pg.Dir, "worktrees", "worktree-"+name))[0]
	if _, err := gitText(ctx, g, pg.Person, "update-ref", p, oid); err != nil {
		return "", err
	}
	pin = p
	return "gitdir: " + filepath.Join(pg.PlaceDir, "worktrees", name) + "\n", nil
}

// AddPlaceModule adds the git directory of the checked-out submodule at
// subPath (a slash path under the person's tree) to pg, as BuildPlaceGitDir
// builds the person's own: dst/modules/<name> holds its HEAD, index, config
// and excludes, its objects are borrowed from the person's
// .git/modules/<name>, and its start commit is pinned in that repository. The
// submodule's .git file must name the person's .git/modules/<name>. It returns
// the .git file to mount over the submodule's own .git: "gitdir:" the place
// path of that directory, pg.PlaceDir/modules/<name>. Like AddPlaceWorktree,
// it runs before the place starts, and on error removes what it made.
func AddPlaceModule(ctx context.Context, g *Git, pg PlaceGitDir, subPath, moduleName string) (generated string, err error) {
	if err := checkID(pg.ID); err != nil {
		return "", err
	}
	if err := checkModuleName(moduleName); err != nil {
		return "", err
	}
	if subPath == "." || !filepath.IsLocal(subPath) || filepath.Clean(subPath) != subPath {
		return "", fmt.Errorf("checkout: %q is not a submodule path under the tree", subPath)
	}
	sub := filepath.Join(pg.Person, filepath.FromSlash(subPath))
	dotGit := filepath.Join(sub, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("checkout: the submodule at %s is not checked out: it has no .git file", subPath)
	}
	content, err := readCapped(dotGit, maxGitFile+1)
	if err != nil {
		return "", err
	}
	modDir := filepath.Join(pg.Person, ".git", "modules", moduleName)
	target, err := gitFileTarget(content, sub)
	if err != nil {
		return "", err
	}
	if target != modDir || !rwIsDir(modDir) {
		return "", fmt.Errorf("checkout: the .git file of %s does not name the person's module directory %s", subPath, modDir)
	}
	common, err := gitText(ctx, g, sub, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	realCommon, cerr := filepath.EvalSymlinks(common)
	realMod, merr := filepath.EvalSymlinks(modDir)
	if cerr != nil || merr != nil || realCommon != realMod {
		return "", fmt.Errorf("checkout: the git directory of %s is not %s", subPath, modDir)
	}

	dst := filepath.Join(pg.Dir, "modules", moduleName)
	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("checkout: %s already exists", dst)
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return "", err
	}
	placeDir := filepath.Join(pg.PlaceDir, "modules", moduleName)
	if _, err := buildGitDir(ctx, g, sub, dst, placeDir, pg.ID); err != nil {
		return "", errors.Join(err, os.RemoveAll(dst))
	}
	return "gitdir: " + placeDir + "\n", nil
}

// checkModuleName refuses a submodule name that is not a clean relative path
// under modules/. A submodule is named by its path in the superproject, so
// libs/sub is a name of two elements; "", ".", an absolute path and any ".."
// element are refused.
func checkModuleName(name string) error {
	if name == "" || name == "." || !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return fmt.Errorf("checkout: the module's name %q is not a clean path under modules/", name)
	}
	return nil
}

// checkElement refuses a name that is not one path element: empty, "." or
// "..", or one with a slash. kind names it in the error.
func checkElement(kind, name string) error {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return fmt.Errorf("checkout: %s %q is not one name", kind, name)
	}
	return nil
}

// gitFileTarget is the directory a .git file's "gitdir:" line names. A
// relative path is resolved from base, the directory that holds the file.
func gitFileTarget(content, base string) (string, error) {
	line, ok := strings.CutPrefix(strings.TrimSpace(content), "gitdir: ")
	if !ok || line == "" {
		return "", errors.New("checkout: a .git file does not begin with \"gitdir: \"")
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(base, line)
	}
	return filepath.Clean(line), nil
}

// sameGitFile is nil when path is a regular .git file of at most maxGitFile
// bytes whose content is content: the file the plan read, still in place.
func sameGitFile(path, content string) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("checkout: %s is not a .git file", path)
	}
	disk, err := readCapped(path, maxGitFile+1)
	if err != nil {
		return err
	}
	if disk != content {
		return fmt.Errorf("checkout: the .git file %s changed since the plan read it", path)
	}
	return nil
}
