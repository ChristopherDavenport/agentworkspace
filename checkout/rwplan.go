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
		f, err := os.Open(full)
		if err != nil {
			return GitEntry{}, fmt.Errorf("checkout: rw walk: %s: %w", p, err)
		}
		b, err := io.ReadAll(io.LimitReader(f, maxGitFile))
		f.Close()
		if err != nil {
			return GitEntry{}, fmt.Errorf("checkout: rw walk: %s: %w", p, err)
		}
		g.Content = string(b)
	default:
		g.Kind = DotGitOther
	}
	return g, nil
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
// relative value resolves from the repository's top; include.path and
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
