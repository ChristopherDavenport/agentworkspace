package checkout

// The rw plan says what a place in rw mode may give the agent of the
// person's own repositories: the git directories it covers, the paths it
// makes read-only, and the .git files a generated file is mounted over. It
// is planned over the person's tree before any place exists, and it reads
// the tree without following a symbolic link. The design is docs/checkout.md,
// "rw mode (planned)".

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// rwMaxEntries bounds FindGitDirs: it reads at most this many directory
// entries of the person's tree, then fails, so a huge tree cannot hold the
// plan up.
const rwMaxEntries = 200000

// maxGitFile is how many bytes of a .git file are kept. A .git file is a
// one-line pointer, and a larger one is refused by the plan.
const maxGitFile = 4 << 10

// GitKind says what a git entry of the person's tree is.
type GitKind string

const (
	// DotGitDir is a .git directory: a repository's own git directory.
	DotGitDir GitKind = "dotgit-dir"
	// DotGitFile is a .git file: a linked worktree's or a submodule's pointer.
	DotGitFile GitKind = "dotgit-file"
	// DotGitSymlink is a .git that is a symbolic link. The plan refuses it.
	DotGitSymlink GitKind = "dotgit-symlink"
	// DotGitOther is a .git of another type, such as a FIFO. The plan refuses it.
	DotGitOther GitKind = "dotgit-other"
	// BareDir is a directory git takes for a git directory with no .git
	// entry: a bare repository, or a git directory anywhere in the tree.
	BareDir GitKind = "bare-dir"
)

// GitEntry is a git directory or a .git entry the walk found.
type GitEntry struct {
	// Path is slash-separated and relative to the root: the .git entry itself
	// (a/.git), or the directory of a bare repository (a/b.git). The root is
	// ".".
	Path string
	Kind GitKind
	// Content is a .git file's content, up to maxGitFile bytes.
	Content string
	// Size is a .git file's size in bytes.
	Size int64
}

// FindGitDirs lists every git directory and .git entry under root, at any
// depth and ignored folders included, by git's own rule: a .git entry of any
// kind, or a directory holding HEAD and either commondir, or both objects and
// refs. The walk never follows a symbolic link (a symlinked directory is not
// entered), and it does not descend into a git directory, which holds git's
// own files. It reads at most rwMaxEntries directory entries of the person's
// tree and fails past that, since the tree is then too large to check. A
// directory it cannot list fails the walk too, since it could hold a
// repository the plan would miss. The result is sorted by Path.
func FindGitDirs(root string) ([]GitEntry, error) {
	return findGitDirs(root, rwMaxEntries)
}

// findGitDirs is FindGitDirs with its bound given.
func findGitDirs(root string, limit int) ([]GitEntry, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("checkout: rw walk of %s: %w", root, err)
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("checkout: rw walk of %s: %w", abs, err)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("checkout: rw walk of %s: not a folder", abs)
	}
	var out []GitEntry
	read := 0
	queue := []string{"."} // slash-separated, relative to abs
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]
		dir := filepath.Join(abs, filepath.FromSlash(rel))
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("checkout: rw walk of %s: reading %s: %w", abs, rel, err)
		}
		read += len(ents)
		if read > limit {
			return nil, fmt.Errorf("checkout: rw walk of %s stopped after %d entries: the person's tree is too large to check for git directories", abs, limit)
		}
		hasDotGit := false
		for _, e := range ents {
			if e.Name() != ".git" {
				continue
			}
			hasDotGit = true
			g, err := dotGitAt(filepath.Join(dir, ".git"), joinRel(rel, ".git"))
			if err != nil {
				return nil, err
			}
			out = append(out, g)
		}
		if !hasDotGit && isGitDir(dir) {
			out = append(out, GitEntry{Path: rel, Kind: BareDir})
			continue
		}
		for _, e := range ents {
			// DirEntry.IsDir is false for a symbolic link, so links are not entered.
			if e.Name() != ".git" && e.IsDir() {
				queue = append(queue, joinRel(rel, e.Name()))
			}
		}
	}
	slices.SortFunc(out, func(a, b GitEntry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// joinRel joins a slash-separated relative directory and a name, with "." for
// the root.
func joinRel(rel, name string) string {
	if rel == "." {
		return name
	}
	return rel + "/" + name
}

// dotGitAt describes the .git entry at full, which the walk gives the path p
// relative to the root. It looks at the entry without following it, and reads
// a regular file's content, capped; it never opens any other type.
func dotGitAt(full, p string) (GitEntry, error) {
	fi, err := os.Lstat(full)
	if err != nil {
		return GitEntry{}, fmt.Errorf("checkout: rw walk: %s: %w", p, err)
	}
	g := GitEntry{Path: p}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		g.Kind = DotGitSymlink
	case fi.IsDir():
		g.Kind = DotGitDir
	case fi.Mode().IsRegular():
		g.Kind = DotGitFile
		g.Size = fi.Size()
		content, err := readCapped(full, maxGitFile)
		if err != nil {
			return GitEntry{}, fmt.Errorf("checkout: rw walk: %s: %w", p, err)
		}
		g.Content = content
	default:
		g.Kind = DotGitOther
	}
	return g, nil
}

// readCapped returns the first limit bytes of the regular file at file.
func readCapped(file string, limit int64) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit))
	return string(b), err
}

// isGitDir reports whether dir is a git directory by git's rule, for a
// directory with no .git entry: a HEAD file, and either a commondir file or
// objects and refs directories. Nothing is followed: each is looked at with
// Lstat.
func isGitDir(dir string) bool {
	if !rwIsFile(filepath.Join(dir, "HEAD")) {
		return false
	}
	if rwIsFile(filepath.Join(dir, "commondir")) {
		return true
	}
	return rwIsDir(filepath.Join(dir, "objects")) && rwIsDir(filepath.Join(dir, "refs"))
}

// rwIsFile reports whether p is a regular file, not following a link.
func rwIsFile(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

// rwIsDir reports whether p is a directory, not following a link.
func rwIsDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// cfgRecord is one entry of git config --list -z: its scope ("system",
// "global", "local", "worktree" or "command"), its origin (for a file,
// "file:" and the path git read, relative to the repository when it is
// local), and its key, which git lower-cases, and value.
type cfgRecord struct {
	scope, origin, key, value string
}

// configRecords lists the configuration git sees in top, with extra arguments
// (--includes, or none). A repository with no configuration lists nothing.
func configRecords(ctx context.Context, g *Git, top string, extra ...string) ([]cfgRecord, error) {
	args := append([]string{"config"}, extra...)
	args = append(args, "--show-origin", "--show-scope", "--list", "-z")
	out, err := g.Run(ctx, top, args...)
	if gitMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Each record is three NUL-terminated fields: scope, origin, then the key
	// and its value, joined by a newline.
	fields := strings.Split(string(out), "\x00")
	var recs []cfgRecord
	for i := 0; i+2 < len(fields); i += 3 {
		key, value, _ := strings.Cut(fields[i+2], "\n")
		recs = append(recs, cfgRecord{scope: fields[i], origin: fields[i+1], key: key, value: value})
	}
	return recs, nil
}

// EffectiveConfigPaths returns the paths, in the tree of the repository at
// repo, that the person's git configuration names: core.hooksPath, which a
// relative value resolves from the repository's top, and, when it ends in an
// element "_" (husky's layout), the directory above it, wherever that lies, the
// repository's top (".") included; include.path and
// includeIf path targets, which resolve from the file that names them; and
// the symbolic links in the default hooks directory, whose targets are the
// hooks of the tree. The configuration is read system, global and local
// together, with includes followed; git's own -c options (the command scope)
// name nothing, since the host runner sets some of them. The result is
// slash-separated and cleaned, relative to repo, and sorted. A path outside
// repo begins with "..": the caller keeps the ones inside its root. Git runs
// only to read configuration and to name the common directory, with the
// host's safe environment; no hook runs.
func EffectiveConfigPaths(ctx context.Context, g *Git, repo string) ([]string, error) {
	top, err := filepath.Abs(repo)
	if err != nil {
		return nil, fmt.Errorf("checkout: config of %s: %w", repo, err)
	}
	plain, err := configRecords(ctx, g, top)
	if err != nil {
		return nil, fmt.Errorf("checkout: config of %s: %w", top, err)
	}
	followed, err := configRecords(ctx, g, top, "--includes")
	if err != nil {
		return nil, fmt.Errorf("checkout: config of %s: %w", top, err)
	}
	home := envValue(g.Env, "HOME")
	// expand resolves a configured value: "~/" from HOME, a relative path from
	// base. An empty value names nothing.
	expand := func(v, base string) string {
		if v == "" {
			return ""
		}
		if strings.HasPrefix(v, "~/") {
			if home == "" {
				return ""
			}
			v = filepath.Join(home, v[2:])
		}
		if !filepath.IsAbs(v) {
			v = filepath.Join(base, v)
		}
		return filepath.Clean(v)
	}
	// fileDir is the directory of the file an origin names, or false for an
	// origin that is no file.
	fileDir := func(origin string) (string, bool) {
		file, ok := strings.CutPrefix(origin, "file:")
		if !ok {
			return "", false
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(top, file)
		}
		return filepath.Dir(file), true
	}

	seen := map[string]bool{}
	var names []string // absolute
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			names = append(names, p)
		}
	}

	// The include targets: each include.path and includeIf.*.path that either
	// listing names, from the file that names it. The plain listing names the
	// conditional includes whether or not their condition holds here.
	for _, recs := range [][]cfgRecord{plain, followed} {
		for _, r := range recs {
			if r.scope == "command" {
				continue
			}
			key := strings.ToLower(r.key)
			if key != "include.path" && !(strings.HasPrefix(key, "includeif.") && strings.HasSuffix(key, ".path")) {
				continue
			}
			if dir, ok := fileDir(r.origin); ok {
				add(expand(r.value, dir))
			}
		}
	}

	// core.hooksPath: the value git reads last, relative to the top.
	var hooks string
	for _, r := range followed {
		if r.scope != "command" && strings.ToLower(r.key) == "core.hookspath" {
			hooks = expand(r.value, top)
		}
	}
	add(hooks)
	// Husky's hooks directory is <dir>/_, whose files run <dir>/<hook>, so <dir>
	// holds what runs as well. It is named wherever it lies: PlanRW refuses one
	// it cannot hold.
	if filepath.Base(hooks) == "_" {
		add(filepath.Dir(hooks))
	}
	if hooks == "" {
		// The default hooks directory is the common directory's hooks, which a
		// linked worktree shares with its repository. Its links into the tree
		// are hooks the tree names.
		out, err := g.Run(ctx, top, "rev-parse", "--git-common-dir")
		if err != nil {
			return nil, fmt.Errorf("checkout: config of %s: %w", top, err)
		}
		hooksDir := expand(filepath.Join(strings.TrimSpace(string(out)), "hooks"), top)
		ents, err := os.ReadDir(hooksDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("checkout: config of %s: hooks: %w", top, err)
		}
		for _, e := range ents {
			if e.Type()&fs.ModeSymlink == 0 {
				continue
			}
			target, err := os.Readlink(filepath.Join(hooksDir, e.Name()))
			if err != nil {
				return nil, fmt.Errorf("checkout: config of %s: hook %s: %w", top, e.Name(), err)
			}
			// A link's target is a file-system path, not a configured one: no "~/".
			if !filepath.IsAbs(target) {
				target = filepath.Join(hooksDir, target)
			}
			add(filepath.Clean(target))
		}
	}

	var rel []string
	for _, p := range names {
		r, err := filepath.Rel(top, p)
		if err != nil {
			return nil, fmt.Errorf("checkout: config of %s: %w", top, err)
		}
		rel = append(rel, filepath.ToSlash(r))
	}
	slices.Sort(rel)
	return slices.Compact(rel), nil
}

// GitIdentity is what CheckIdentity re-checks: a git directory's device and
// inode, or a .git file's content, as the plan found them.
type GitIdentity struct {
	Path     string // relative to the root
	Kind     GitKind
	Dev, Ino uint64 // a git directory's device and inode
	Content  string // a .git file's content
}

// RWPlan is what a place in rw mode covers, what it makes read-only, and what
// it refuses. Every list is sorted, slash-separated and relative to the root.
type RWPlan struct {
	// Covered are the .git directories of the cloned repositories: the place's
	// own git directory covers each one.
	Covered []string
	// GitFiles are the .git files of a cloned repository or inside one, a
	// linked worktree's or a submodule's: a generated file is mounted over each.
	GitFiles []GitEntry
	// ReadOnly are each repository rw does not clone, whole, the other git
	// entries (a repository past the walk's depth, a bare one, a .git file no
	// clone holds), the paths the configuration names, each cloned
	// repository's .husky, and the empty directories of the submodules a clone
	// holds but has not checked out. Each is mounted read-only over itself. A
	// path that another of them holds, with no covered directory between, is
	// left out.
	ReadOnly []string
	// MountPoints are the directories from the root down to each path above,
	// the root excluded, parent first. Each must be a mount point of its own,
	// so that a rename cannot move a covered or read-only path. A directory that
	// is covered or read-only, or lies under one, is not listed: it is a mount
	// already, or cannot be renamed, or is the place's own.
	MountPoints []string
	// Husky are the husky directories the plan holds read-only: each cloned
	// repository's .husky, and the directory above a core.hooksPath that ends in
	// "_". A place with any has HUSKY=0 in its environment, unless the caller
	// sets HUSKY. A directory here may be held by a read-only directory above it,
	// and so not be in ReadOnly.
	Husky []string
	// Identity is what CheckIdentity re-checks before host git runs in a
	// repository, at the return or after.
	Identity []GitIdentity
	// Refuse are the reasons rw cannot be made safe for this tree. A plan with
	// any reason is not used.
	Refuse []string
}

// PlanRW plans rw mode over the tree at root. cloned are the repositories the
// clone plan would clone, and unclonable those it would not, both relative to
// root ("." or "" for the root itself). Each unclonable one is held read-only
// whole, with a generated file over its own .git file when it is a clone's
// submodule; one that is the root, or that holds a cloned one, is a refusal. It
// finds the git
// entries with FindGitDirs, each clone's .husky at its top, the paths the
// configuration of each clone names with EffectiveConfigPaths, and the
// gitlinks of each clone that are not checked out. What it cannot make safe
// goes into Refuse rather than into an error: a symbolic link named .git, a
// .git file over 4 KiB, a cloned repository with no .git, a .husky or a
// configured path that crosses a symbolic link, a configured path that does
// not exist yet, husky's hooks at the top of the root or of the repository
// whose configuration names them, a submodule with no folder, a path both
// covered and read-only, and any walk or git call that fails. Only a cancelled
// context is an error. Host git runs in the clones only, never in a place.
func PlanRW(ctx context.Context, g *Git, root string, cloned, unclonable []string) (RWPlan, error) {
	var plan RWPlan
	abs, err := filepath.Abs(root)
	if err != nil {
		return plan, fmt.Errorf("checkout: rw plan of %s: %w", root, err)
	}
	refuse := func(format string, args ...any) {
		plan.Refuse = append(plan.Refuse, fmt.Sprintf(format, args...))
	}
	entries, err := FindGitDirs(abs)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return RWPlan{}, cerr
		}
		refuse("%v", err)
		return plan, nil
	}
	var clones []string
	for _, c := range cloned {
		clones = append(clones, cleanRel(c))
	}
	slices.Sort(clones)
	clones = slices.Compact(clones)

	covered := map[string]bool{}
	gitFiles := map[string]GitEntry{}
	ro := map[string]bool{}
	// A repository rw does not clone is held whole, as clone mode holds it: its
	// hooks, its .husky and the paths its configuration names lie in it.
	whole := map[string]bool{}
	for _, u := range unclonable {
		u = cleanRel(u)
		if u == "." {
			refuse("the repository at the location is not one rw clones, and rw cannot hold the whole location read-only")
			continue
		}
		for _, c := range clones {
			if c == u || strings.HasPrefix(c, u+"/") {
				refuse("the repository %s lies in %s, which rw does not clone and holds read-only: use clone mode", c, u)
			}
		}
		if err := checkTreePath(abs, u); err != nil {
			refuse("the repository %s, which rw does not clone: %v", u, err)
			continue
		}
		whole[u], ro[u] = true, true
	}
	byPath := map[string]GitEntry{}
	for _, e := range entries {
		byPath[e.Path] = e
	}
	for _, e := range entries {
		switch e.Kind {
		case DotGitSymlink:
			refuse("the .git at %s is a symbolic link: rw does not follow one", e.Path)
		case DotGitOther:
			refuse("the .git at %s is neither a file nor a directory", e.Path)
		}
	}
	for _, c := range clones {
		gp := path.Join(c, ".git")
		e, ok := byPath[gp]
		if !ok {
			refuse("cloned repository %s has no .git entry", c)
			continue
		}
		if e.Kind == DotGitDir {
			covered[gp] = true
		}
	}
	for _, e := range entries {
		switch e.Kind {
		case DotGitFile:
			if e.Size > maxGitFile {
				refuse("the .git file at %s is %d bytes, over %d: not a git pointer", e.Path, e.Size, maxGitFile)
				continue
			}
			dir := path.Dir(e.Path)
			generated := insideClone(dir, clones) && !atOrUnder(dir, whole)
			// A submodule held whole keeps a generated file when a clone owns
			// it: git in the clone reads its submodules, and fails when one's
			// .git file names a directory the place lacks.
			if whole[dir] && !atOrUnder(path.Dir(dir), whole) {
				f, err := rwFileOwner(e, abs)
				generated = err == nil && f.module && slices.Contains(clones, f.owner)
			}
			if generated {
				gitFiles[e.Path] = e
			} else {
				ro[e.Path] = true
			}
		case DotGitDir, BareDir:
			if !covered[e.Path] {
				ro[e.Path] = true
			}
		}
	}

	// Each clone's .husky, the paths the configuration names, and the gitlinks
	// not checked out.
	husky := map[string]bool{}
	for _, c := range clones {
		// The hook files husky runs are in the tree, whatever core.hooksPath
		// says, so an existing .husky is read-only. None is made.
		h := path.Join(c, ".husky")
		if _, err := os.Lstat(filepath.Join(abs, filepath.FromSlash(h))); !errors.Is(err, fs.ErrNotExist) {
			if err := checkTreePath(abs, h); err != nil {
				refuse("the husky directory %s: %v", h, err)
			} else {
				ro[h], husky[h] = true, true
			}
		}

		repo := filepath.Join(abs, filepath.FromSlash(c))
		named, err := EffectiveConfigPaths(ctx, g, repo)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return RWPlan{}, cerr
			}
			refuse("%v", err)
			continue
		}
		for _, p := range named {
			full := path.Join(c, p)
			if full == ".." || strings.HasPrefix(full, "../") {
				continue // outside the root: not in the tree
			}
			// The directory above a hooks directory "_" is husky's, named by
			// EffectiveConfigPaths. It may be a repository of its own, such as a
			// submodule: it is held all the same, as .husky is.
			above := slices.Contains(named, path.Join(p, "_"))
			if above && (full == "." || full == c) {
				top := full
				if top == "." {
					top = "the location"
				}
				refuse("husky's hooks are at the top of %s (the core.hooksPath of %s ends in _), which rw cannot make read-only alone: use clone mode", top, c)
				continue
			}
			if full == "." || (slices.Contains(clones, full) && !above) {
				refuse("the git configuration of %s names the top of a repository, which rw cannot make read-only alone", c)
				continue
			}
			if err := checkTreePath(abs, full); err != nil {
				refuse("the git configuration of %s names %s: %v", c, full, err)
				continue
			}
			ro[full] = true
			if above {
				husky[full] = true
			}
		}
		links, err := gitlinks(ctx, g, repo)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return RWPlan{}, cerr
			}
			refuse("the submodules of %s: %v", c, err)
			continue
		}
		for _, l := range links {
			full := path.Join(c, l)
			if _, err := os.Lstat(filepath.Join(abs, filepath.FromSlash(full))); errors.Is(err, fs.ErrNotExist) {
				refuse("the submodule %s does not exist: run git submodule update --init in the repository that holds it", full)
				continue
			}
			if err := checkTreePath(abs, full); err != nil {
				refuse("the submodule %s: %v", full, err)
				continue
			}
			if _, err := os.Lstat(filepath.Join(abs, filepath.FromSlash(full), ".git")); err == nil {
				continue // checked out: its .git is an entry the walk found
			}
			if !rwIsDir(filepath.Join(abs, filepath.FromSlash(full))) {
				refuse("the submodule %s is neither checked out nor an empty folder", full)
				continue
			}
			ro[full] = true
		}
	}

	for p := range ro {
		if covered[p] {
			refuse("%s is both covered and read-only", p)
		}
		if _, ok := gitFiles[p]; ok {
			refuse("%s is both a generated .git file and read-only", p)
		}
	}
	plan.Covered = sortedKeys(covered)
	plan.Husky = sortedKeys(husky)
	// A read-only path inside another is read-only already, and a mount of its
	// own would only be one more: an include file in a hooks directory, the
	// hooks directory husky keeps in .husky.
	for _, p := range sortedKeys(ro) {
		if !heldReadOnly(p, ro, covered) {
			plan.ReadOnly = append(plan.ReadOnly, p)
		}
	}
	for _, e := range gitFiles {
		plan.GitFiles = append(plan.GitFiles, e)
	}
	slices.SortFunc(plan.GitFiles, func(a, b GitEntry) int { return strings.Compare(a.Path, b.Path) })

	mounts := map[string]bool{}
	for _, p := range slices.Concat(plan.Covered, plan.ReadOnly, gitFilePaths(plan.GitFiles)) {
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			// A mount point is mounted read-write from the person's tree, so
			// none is made at or under a read-only path, which it would open,
			// or a covered one, where it would show the person's git directory.
			if !atOrUnder(d, ro) && !atOrUnder(d, covered) {
				mounts[d] = true
			}
		}
	}
	plan.MountPoints = sortedKeys(mounts)

	for _, e := range entries {
		switch e.Kind {
		case DotGitDir, BareDir:
			fi, err := os.Lstat(filepath.Join(abs, filepath.FromSlash(e.Path)))
			if err != nil {
				refuse("%s cannot be checked: %v", e.Path, err)
				continue
			}
			dev, ino, err := identityOf(fi)
			if err != nil {
				refuse("%s cannot be checked: %v", e.Path, err)
				continue
			}
			plan.Identity = append(plan.Identity, GitIdentity{Path: e.Path, Kind: e.Kind, Dev: dev, Ino: ino})
		case DotGitFile:
			if e.Size <= maxGitFile {
				plan.Identity = append(plan.Identity, GitIdentity{Path: e.Path, Kind: e.Kind, Content: e.Content})
			}
		}
	}
	slices.SortFunc(plan.Identity, func(a, b GitIdentity) int { return strings.Compare(a.Path, b.Path) })

	slices.Sort(plan.Refuse)
	plan.Refuse = slices.Compact(plan.Refuse)
	return plan, nil
}

// heldReadOnly reports whether a read-only mount above p, a slash-separated
// path, already makes p read-only: the nearest directory above p that ro or
// covered holds is one of ro's. A covered directory between them is a writable
// mount over the read-only one, so p needs a mount of its own.
func heldReadOnly(p string, ro, covered map[string]bool) bool {
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if covered[d] {
			return false
		}
		if ro[d] {
			return true
		}
	}
	return false
}

// atOrUnder reports whether p, a slash-separated path, or a directory above it
// is in set.
func atOrUnder(p string, set map[string]bool) bool {
	for d := p; d != "." && d != "/"; d = path.Dir(d) {
		if set[d] {
			return true
		}
	}
	return false
}

// CheckIdentity re-checks the identities a plan made under root: each git
// directory must still be the directory of the same device and inode, and
// each .git file must still hold the content the plan read. A mismatch, or an
// entry that is gone, is an error that names it; the errors are joined. RW3
// runs it before host git runs in a repository, at the return or after, so a
// rename that moves a covered repository is caught.
func CheckIdentity(root string, ids []GitIdentity) error {
	var errs []error
	for _, id := range ids {
		full := filepath.Join(root, filepath.FromSlash(id.Path))
		fi, err := os.Lstat(full)
		if err != nil {
			errs = append(errs, fmt.Errorf("checkout: %s is gone: %w", id.Path, err))
			continue
		}
		switch id.Kind {
		case DotGitDir, BareDir:
			dev, ino, err := identityOf(fi)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("checkout: %s: %w", id.Path, err))
			case !fi.IsDir():
				errs = append(errs, fmt.Errorf("checkout: %s is no longer a directory", id.Path))
			case dev != id.Dev || ino != id.Ino:
				errs = append(errs, fmt.Errorf("checkout: %s is not the directory the plan found: its device or inode changed", id.Path))
			}
		case DotGitFile:
			content, err := readCapped(full, maxGitFile+1)
			if err != nil || !fi.Mode().IsRegular() || content != id.Content {
				errs = append(errs, fmt.Errorf("checkout: %s changed: its content is not the one the plan read", id.Path))
			}
		default:
			errs = append(errs, fmt.Errorf("checkout: %s: a %s has no identity to check", id.Path, id.Kind))
		}
	}
	return errors.Join(errs...)
}

// gitlinks are the paths, relative to the repository at dir, of the gitlinks
// its index holds (mode 160000): its submodules, checked out or not, from
// git's -z listing, cut at the first tab of each record.
func gitlinks(ctx context.Context, g *Git, dir string) ([]string, error) {
	out, err := g.Run(ctx, dir, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, rec := range strings.Split(string(out), "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		if mode, _, _ := strings.Cut(meta, " "); mode == "160000" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// checkTreePath is nil when rel, a slash-separated path under root, exists and
// crosses no symbolic link: each of its components is looked at with Lstat.
// A missing component is reported as such.
func checkTreePath(root, rel string) error {
	cur := root
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%s does not exist yet: rw refuses a path the agent could make", rel)
			}
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s crosses a symbolic link: rw does not follow one", rel)
		}
	}
	return nil
}

// insideClone reports whether dir, slash-separated and relative to the root,
// is one of the clones or lies inside one. The clone "." holds everything.
func insideClone(dir string, clones []string) bool {
	for _, c := range clones {
		if c == "." || dir == c || strings.HasPrefix(dir, c+"/") {
			return true
		}
	}
	return false
}

// cleanRel is a path relative to the root, slash-separated and cleaned, with
// "" as the root "."
func cleanRel(p string) string {
	if p == "" {
		return "."
	}
	return path.Clean(filepath.ToSlash(p))
}

// sortedKeys is the keys of set, sorted.
func sortedKeys(set map[string]bool) []string {
	var out []string
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// gitFilePaths are the paths of entries, in their order.
func gitFilePaths(es []GitEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Path)
	}
	return out
}
