package checkout

// The walk finds the repositories a location on the computer holds: the
// repository it is, or those in the folder, their checked-out submodules
// and worktrees, and the repositories below their untracked and ignored
// directories. Git runs here, on the host, through the Git runner, and the
// walk never follows a symbolic link. It is a port of dax's internal/box
// tree walk (#283).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/ChristopherDavenport/agentworkspace"
)

// maxDepth is how many path components below the location the walk reads
// on the file system. A directory deeper than that is counted, not read.
const maxDepth = 8

// errNoRepository is the refusal of a walk that finds no repository.
var errNoRepository = errors.New("holds no git repository")

// notRepository is the reason a directory with a .git that git does not take
// as its own repository is unclonable. Nothing inside such a directory is
// walked.
const notRepository = "not a repository"

// Tree is what a walk of a location found.
type Tree struct {
	// Location is the absolute path the walk started at, with its symbolic
	// links resolved. Each Repo's Path is relative to it.
	Location string
	// Repos are the repositories found, shallower before deeper, then by
	// path. A repository below an ignored directory of its parent is listed
	// too, and one that cannot be cloned is bound read-only.
	Repos []agentworkspace.Repo
	// DeepDirs counts the directories past the walk depth. They are counted,
	// not walked, so the repositories in them are not seen.
	DeepDirs int
	// Bare counts the bare repositories the walk found. They are counted and
	// not descended.
	Bare int
	// Unreadable counts the directories the walk could not list, which it
	// skips.
	Unreadable int
	// Ignored are the directories their repository ignores, relative to
	// Location, in the order the walk met them. Each is a directory the
	// repository's ignore rules cover as a whole, such as build output, and
	// the walk visits it as it does an untracked one.
	Ignored []string
}

// Walk walks location for its repositories. A location in a repository is
// refused, since the place is made over the location and a repository above
// it cannot be reported relative to it; the person points at that
// repository instead. A repository that cannot be cloned is an error unless
// it lies below an ignored directory of its parent, where it is listed
// read-only. A location holding no repository is an error too.
func Walk(ctx context.Context, g *Git, location string) (Tree, error) {
	abs, err := filepath.Abs(location)
	if err != nil {
		return Tree{}, fmt.Errorf("checkout: walk %s: %w", location, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Tree{}, fmt.Errorf("checkout: walk %s: %w", location, err)
	}
	w := &walk{ctx: ctx, g: g, root: resolved, seen: map[string]bool{}}
	var walkErr error
	out, err := g.Run(ctx, resolved, "rev-parse", "--show-toplevel")
	top := strings.TrimSpace(string(out))
	if hasGit(resolved) && (err != nil || top == "") {
		// A .git here that git will not take is a broken or refused repository,
		// never a plain folder, so git's answer is the walk's.
		if err == nil {
			err = errors.New(notRepository)
		}
		return Tree{}, fmt.Errorf("checkout: %s: %w", resolved, err)
	}
	if err == nil && top != "" {
		if real, err := filepath.EvalSymlinks(top); err == nil {
			top = real
		}
		if top != resolved {
			return Tree{}, fmt.Errorf("checkout: %s lies inside the repository %s: make the place over that repository", resolved, top)
		}
		walkErr = w.addRepo(resolved, false)
	} else {
		walkErr = w.descend(resolved, false)
	}
	if walkErr != nil {
		return Tree{}, walkErr
	}
	if len(w.repos) == 0 {
		return Tree{}, fmt.Errorf("checkout: %s %w: git init it, or point the place at a folder that holds one", resolved, errNoRepository)
	}
	// The first refused repository is the first by path.
	byPath := slices.Clone(w.repos)
	slices.SortFunc(byPath, func(a, b found) int { return strings.Compare(a.path, b.path) })
	for _, r := range byPath {
		if r.repo.Unclonable != "" && !r.ignored {
			return Tree{}, fmt.Errorf("checkout: %s: %s", r.path, r.repo.Unclonable)
		}
	}
	slices.SortFunc(w.repos, func(a, b found) int {
		if c := cmp.Compare(a.depth, b.depth); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	t := Tree{Location: resolved, DeepDirs: w.deep, Bare: w.bare, Unreadable: w.unreadable}
	for _, r := range w.repos {
		rel, err := filepath.Rel(resolved, r.path)
		if err != nil {
			return Tree{}, fmt.Errorf("checkout: walk %s: %w", r.path, err)
		}
		repo := r.repo
		repo.Path = rel
		repo.ReadOnly = r.ignored && repo.Unclonable != ""
		t.Repos = append(t.Repos, repo)
	}
	for _, d := range w.ignored {
		rel, err := filepath.Rel(resolved, d)
		if err != nil {
			return Tree{}, fmt.Errorf("checkout: walk %s: %w", d, err)
		}
		t.Ignored = append(t.Ignored, rel)
	}
	return t, nil
}

// walk is one walk: the location, what it has found, and the paths it has
// already recorded as repositories.
type walk struct {
	ctx        context.Context
	g          *Git
	root       string
	seen       map[string]bool
	repos      []found
	ignored    []string // absolute, in the order the walk met them
	deep       int
	bare       int
	unreadable int
}

// found is a repository the walk recorded. path is absolute, and repo has
// its Path left empty until the walk is done.
type found struct {
	path    string
	depth   int
	ignored bool
	repo    agentworkspace.Repo
}

// addRepo records the repository at p, unless the walk has recorded it
// already, and then walks inside it: its submodules, its worktrees within
// the location, and the repositories below its untracked and ignored
// directories. A repository inherits ignored from the one that holds it, and
// one found below an ignored directory is ignored. A submodule is walked as a
// repository of its own, so its submodules are found from its own index.
func (w *walk) addRepo(p string, ignored bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if w.seen[p] {
		return nil
	}
	w.seen[p] = true
	repo, reason, err := w.inspect(p)
	if err != nil {
		return err
	}
	repo.Unclonable = reason
	w.repos = append(w.repos, found{path: p, depth: w.depth(p), ignored: ignored, repo: repo})
	if reason == notRepository {
		return nil
	}
	subs, err := w.submodules(p)
	if err != nil {
		return err
	}
	for _, s := range subs {
		// A gitlink whose path is a link is not a submodule of this repository:
		// it is left out, and so is what the link leads to.
		if full := filepath.Join(p, s); w.real(full) && hasGit(full) {
			if err := w.addRepo(full, ignored); err != nil {
				return err
			}
		}
	}
	wts, err := w.worktrees(p)
	if err != nil {
		return err
	}
	for _, wt := range wts {
		resolved, err := filepath.EvalSymlinks(wt)
		if err != nil || resolved == p || !w.inRoot(resolved) || !hasGit(resolved) {
			continue
		}
		if err := w.addRepo(resolved, ignored); err != nil {
			return err
		}
	}
	// The ignored directories are visited first. A repository below one that
	// is also inside an untracked directory is then reached as ignored, so it
	// keeps the ignored mark; visited the other way round, it would be
	// recorded as untracked and refuse the walk.
	ignoredDirs, err := w.collapsedDirs(p, "--ignored")
	if err != nil {
		return err
	}
	for _, d := range ignoredDirs {
		full := filepath.Join(p, d)
		if !w.real(full) {
			continue
		}
		if !slices.Contains(w.ignored, full) {
			w.ignored = append(w.ignored, full)
		}
		if err := w.visit(full, true); err != nil {
			return err
		}
	}
	untracked, err := w.collapsedDirs(p)
	if err != nil {
		return err
	}
	for _, d := range untracked {
		if err := w.visit(filepath.Join(p, d), ignored); err != nil {
			return err
		}
	}
	return nil
}

// visit looks at dir, a directory the walk reaches outside any repository it
// has taken as a whole: a repository is recorded, a bare repository is
// counted and not descended, and any other directory is descended. A
// directory deeper than maxDepth is counted in deep and not read.
func (w *walk) visit(dir string, ignored bool) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if w.depth(dir) > maxDepth {
		w.deep++
		return nil
	}
	if !w.real(dir) {
		return nil
	}
	if hasGit(dir) {
		return w.addRepo(dir, ignored)
	}
	if isBare(dir) {
		w.bare++
		return nil
	}
	return w.descend(dir, ignored)
}

// descend visits each subdirectory of dir. A symbolic link is not a
// directory to the entry's type, so links are skipped and never followed,
// and a loop of them cannot hang the walk.
func (w *walk) descend(dir string, ignored bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrPermission) {
		// A directory this user cannot list (a root-owned leftover) holds
		// nothing the walk could clone: skipped and counted.
		w.unreadable++
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".git" {
			continue
		}
		if err := w.visit(filepath.Join(dir, e.Name()), ignored); err != nil {
			return err
		}
	}
	return nil
}

// depth is the number of path components of p below the location; the
// location itself is 0.
func (w *walk) depth(p string) int {
	rel, err := filepath.Rel(w.root, p)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

// real reports whether full is a path inside the location that holds no
// symbolic link: its resolved path is itself, and it lies below the root,
// which is resolved once, when the walk starts. A path that does not resolve
// is not real. The walk recurses only into real paths, so a directory swapped
// for a link after the listing that named it is not stepped through.
func (w *walk) real(full string) bool {
	resolved, err := filepath.EvalSymlinks(full)
	return err == nil && resolved == full && w.inRoot(full)
}

// inRoot reports whether p is the location or lies below it.
func (w *walk) inRoot(p string) bool {
	rel, err := filepath.Rel(w.root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// inspect reads the repository at p: its start oid, branch and remote, and
// why it cannot be cloned, "" when it can. The reasons are checked in order,
// and the first one holds. A .git that git does not take as p's own
// repository is "not a repository", since git must find p as the top of one.
// Only a git call that fails for another reason is an error.
func (w *walk) inspect(p string) (agentworkspace.Repo, string, error) {
	var repo agentworkspace.Repo
	top, err := w.text(p, "rev-parse", "--show-toplevel")
	if err != nil {
		if cerr := w.ctx.Err(); cerr != nil {
			return repo, "", cerr
		}
		return repo, notRepository, nil
	}
	if !samePath(top, p) {
		return repo, notRepository, nil
	}
	out, err := w.g.Run(w.ctx, p, "rev-parse", "-q", "--verify", "HEAD")
	if err != nil {
		if cerr := w.ctx.Err(); cerr != nil {
			return repo, "", cerr
		}
		// Only git's answer "no" is an unborn HEAD. Any other failure is not one.
		if !gitMissing(err) {
			return repo, "", err
		}
		return repo, "unborn HEAD: make the first commit", nil
	}
	repo.Head = strings.TrimSpace(string(out))
	if repo.Branch, err = w.text(p, "symbolic-ref", "-q", "--short", "HEAD"); err != nil && !gitMissing(err) {
		return repo, "", err
	}
	remote, ok, err := w.config(p, "remote.origin.url")
	if err != nil {
		return repo, "", err
	}
	if ok {
		repo.Remote = redactRemote(remote)
	}
	unmerged, err := w.g.Run(w.ctx, p, "ls-files", "-u")
	if err != nil {
		return repo, "", err
	}
	if len(unmerged) > 0 {
		return repo, "unmerged paths: finish the merge", nil
	}
	shallow, err := w.text(p, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return repo, "", err
	}
	if shallow == "true" {
		return repo, "shallow clone: fetch its full history", nil
	}
	partial, err := w.partial(p)
	if err != nil {
		return repo, "", err
	}
	if partial {
		return repo, partialRepo, nil
	}
	format, err := w.text(p, "rev-parse", "--show-object-format")
	if err != nil {
		return repo, "", err
	}
	if format != "sha1" {
		return repo, "object format " + format + " is not sha1", nil
	}
	return repo, "", nil
}

// partialRepo says why a partial repository is not taken.
const partialRepo = "partial clone: fetch its missing objects"

// partial reports whether the repository at p is a partial clone: an
// extensions.partialclone is set, or a remote is a promisor.
func (w *walk) partial(p string) (bool, error) {
	if _, ok, err := w.config(p, "extensions.partialclone"); err != nil || ok {
		return ok, err
	}
	out, err := w.g.Run(w.ctx, p, "config", "--type=bool", "--get-regexp", `^remote\..*\.promisor$`)
	if gitMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == "true" {
			return true, nil
		}
	}
	return false, nil
}

// text runs git in p and returns its trimmed output.
func (w *walk) text(p string, args ...string) (string, error) {
	out, err := w.g.Run(w.ctx, p, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// config is the value of the config key in the repository at p; ok is false
// when the key is unset.
func (w *walk) config(p, key string) (value string, ok bool, err error) {
	value, err = w.text(p, "config", "--get", key)
	if gitMissing(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// redactRemote is a remote's address with the user and password taken out, so
// a token in it never reaches a Repo or a clone's config. A helper prefix such
// as "hg::" is kept. A URL is cut by hand rather than parsed: the userinfo ends
// at the authority's last '@', so a '#' or '?' in it is not a fragment. An
// address with a control character or white space, or with a '#' or '?' in its
// host once the userinfo is out, is odd, and "" is returned for it. An address
// with no "://" is scp-like, and is cut by scpAddress. An address with neither
// "://" nor "@" holds no userinfo to take out, so it is a local path or a plain
// host:path and is kept as it is, white space included; only a control
// character drops it.
func redactRemote(raw string) string {
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return ""
	}
	if !strings.Contains(raw, "://") && !strings.Contains(raw, "@") {
		return raw
	}
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return ""
	}
	prefix, rest := "", raw
	// A helper prefix names a helper, which holds no '/'; an address's "::"
	// inside a URL, as in an IPv6 host, is not one.
	if i := strings.LastIndex(raw, "::"); i >= 0 && !strings.Contains(raw[:i], "/") {
		prefix, rest = raw[:i+2], raw[i+2:]
	}
	scheme, after, ok := strings.Cut(rest, "://")
	if !ok {
		return prefix + scpAddress(rest)
	}
	authority, path := after, ""
	if i := strings.IndexByte(after, '/'); i >= 0 {
		authority, path = after[:i], after[i:]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	if strings.ContainsAny(authority, "#?") {
		return ""
	}
	return prefix + scheme + "://" + authority + path
}

// scpAddress is a scp-like address, [user[:secret]@]host:path, with its
// userinfo taken out when a secret may be in it. The userinfo ends at the last
// '@', since a host holds none. A userinfo with a ':' holds a password, so it
// goes with the '@' and the address is host:path. A plain user, such as git in
// git@github.com:o/r.git, is kept. A secret may hold a '/', so no '/' test
// guards the cut: a local path with a ':' before an '@' loses its prefix, which
// is the lesser harm.
func scpAddress(s string) string {
	at := strings.LastIndexByte(s, '@')
	if at < 0 || !strings.Contains(s[:at], ":") {
		return s
	}
	return s[at+1:]
}

// submodules are the paths, relative to the repository at p, of the gitlinks
// its index holds (mode 160000): its submodules, checked out or not. The index
// names each one with its exact path, so a path with a space is kept, and a
// gitlink with no .gitmodules entry is listed too. Each record is
// "<mode> <oid> <stage>\t<path>", NUL-terminated (-z), so the path is cut at
// the first tab and never quoted.
func (w *walk) submodules(p string) ([]string, error) {
	out, err := w.g.Run(w.ctx, p, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		if mode, _, _ := strings.Cut(meta, " "); mode == "160000" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// worktrees are the paths of the worktrees git lists for the repository at
// p, the repository itself among them.
func (w *walk) worktrees(p string) ([]string, error) {
	out, err := w.g.Run(w.ctx, p, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// collapsedDirs are the directories git collapses in the untracked files of
// the repository at p: the untracked ones, or with ignored the ignored ones,
// each as the top it stops at, with its trailing "/" dropped.
func (w *walk) collapsedDirs(p string, ignored ...string) ([]string, error) {
	args := append([]string{"ls-files", "-z", "--others", "--exclude-standard", "--directory"}, ignored...)
	out, err := w.g.Run(w.ctx, p, args...)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range strings.Split(string(out), "\x00") {
		if d, ok := strings.CutSuffix(e, "/"); ok && d != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs, nil
}

// samePath reports whether a and b name the same directory once their symbolic
// links are resolved. A path that does not resolve, or an empty one, is not the
// same as any.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return ra == rb
}

// hasGit reports whether dir holds a .git that is a directory (a repository)
// or a regular file (a worktree or a submodule). A symbolic link named .git
// is not one.
func hasGit(dir string) bool {
	fi, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && (fi.IsDir() || fi.Mode().IsRegular())
}

// isBare reports whether dir is a bare repository: a HEAD file, and objects
// and refs directories. It is checked only where hasGit is false.
func isBare(dir string) bool {
	head, err := os.Lstat(filepath.Join(dir, "HEAD"))
	if err != nil || !head.Mode().IsRegular() {
		return false
	}
	for _, d := range []string{"objects", "refs"} {
		fi, err := os.Lstat(filepath.Join(dir, d))
		if err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}
