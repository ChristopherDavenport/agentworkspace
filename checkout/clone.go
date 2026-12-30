package checkout

// The clone of each repository a place works in. It is made on the host
// before the place starts, from the person's repository. The clone carries the
// person's dirty and untracked files, and holds its own copy of the history it
// starts from and nothing else of the repository's objects. It records the
// clone's start state, and pins in the repository what the maker's own
// repositories borrow. It is a port of dax's internal/box clone.go (#283). The
// design is docs/checkout.md.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ObjectsMount is where the object directories an rw place's repositories
// borrow are mounted read-only in the place, one per directory:
// ObjectsMount/0, /1, ... A clone borrows none.
const ObjectsMount = "/checkout/objects"

// ObjectSlots numbers the host object directories an rw place borrows:
// each directory is mounted once, at ObjectsMount/<its slot>. Worktrees of one
// repository share its object directory, and repositories may borrow the same
// alternate, so a directory taken again keeps its slot. The zero value is ready
// to use, and its methods are safe for concurrent use.
type ObjectSlots struct {
	mu    sync.Mutex // guards dirs and index
	dirs  []string
	index map[string]int
}

// Slot is the slot of the host object directory dir: the one it already has,
// or the next free one.
func (s *ObjectSlots) Slot(dir string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i, ok := s.index[dir]; ok {
		return i
	}
	if s.index == nil {
		s.index = map[string]int{}
	}
	i := len(s.dirs)
	s.dirs = append(s.dirs, dir)
	s.index[dir] = i
	return i
}

// Dirs is the host object directories in slot order: Dirs()[i] is mounted at
// ObjectsMount/i.
func (s *ObjectSlots) Dirs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.dirs)
}

// Clone makes the clone of the repository at repo in cloneDir, which must not
// exist yet, for the place id, and returns the clone's start state as the
// manifest records it. The clone holds the history of the commit it starts at
// and the start tree, as a pack of its own, and borrows nothing: what else the
// repository's object store has (other branches, dropped commits, stashes, a
// file staged once) is not in the place. So a branch, remote branch or tag is
// in the clone only when that history holds the commit it names. RefsLeftOut
// names the rest. Where the repository is shallow, the clone lacks what it does; a
// partial one is refused, since git's gc and log -p fail in a clone of it.
//
// from is a branch to start from. When the repository has refs/heads/<from>,
// the clone's HEAD is that branch and its working tree is the branch's tip:
// nothing the repository's working tree holds (no tracked change, deletion or
// untracked file) is carried, and there is no stash. Otherwise, including from
// "", the clone starts from the repository's HEAD as it is, with what its
// working tree holds. On any error cloneDir is removed and the pins this clone
// made are deleted.
func Clone(ctx context.Context, g *Git, id, repo, cloneDir, from string) (rc ManifestRepo, err error) {
	defer func() {
		if err != nil {
			rc = ManifestRepo{}
			err = fmt.Errorf("checkout: clone of %s: %w", repo, err)
		}
	}()
	if err := checkID(id); err != nil {
		return rc, err
	}
	cloneDir, err = filepath.Abs(cloneDir)
	if err != nil {
		return rc, err
	}
	if _, err := os.Lstat(cloneDir); err == nil {
		return rc, fmt.Errorf("checkout: %s already exists", cloneDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return rc, err
	}

	// When the start is a resume branch, its tree is one an agent wrote: every host
	// git call that reads or writes that tree or its index runs with none of the
	// person's configuration, so no filter driver of theirs runs over it. The
	// person's own tree (no resume) is checked out with their configuration.
	work := g
	if from != "" {
		work = g.NoPersonConfig()
	}

	// Step 0: what a clone cannot be made from.
	top, err := repoTop(ctx, g, repo)
	if err != nil {
		return rc, err
	}
	if _, err := gitText(ctx, g, top, "rev-parse", "-q", "--verify", "HEAD"); err != nil {
		return rc, errors.New("checkout: no commit yet: make the first commit")
	}
	if partial, err := (&walk{ctx: ctx, g: g}).partial(top); err != nil {
		return rc, err
	} else if partial {
		return rc, errors.New("checkout: " + partialRepo)
	}
	if from != "" {
		if err := checkBranch(ctx, g, top, from); err != nil {
			return rc, err
		}
	}
	tip, err := branchTip(ctx, g, top, from)
	if err != nil {
		return rc, err
	}
	if tip == "" {
		// Only a clone of the working tree carries its unmerged paths; one
		// that starts from a branch carries nothing from the working tree.
		unmerged, err := g.Run(ctx, top, "ls-files", "-u")
		if err != nil {
			return rc, err
		}
		if len(unmerged) > 0 {
			return rc, errors.New("checkout: unmerged paths: finish the merge")
		}
	}
	common, err := gitText(ctx, g, top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return rc, err
	}
	dirs, err := objectDirs(common)
	if err != nil {
		return rc, err
	}

	// Step 1: the clone. While it is made it borrows the host's objects, until
	// step 7.
	if err := os.MkdirAll(filepath.Dir(cloneDir), 0o700); err != nil {
		return rc, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(cloneDir)
			// Only this clone's pins: another clone of the same repository may
			// be made at the same time.
			for _, p := range pinRefs(id, cloneDir) {
				if _, uerr := gitText(context.WithoutCancel(ctx), g, top, "update-ref", "-d", p); uerr != nil {
					err = errors.Join(err, uerr)
				}
			}
		}
	}()
	if _, err := gitText(ctx, g, filepath.Dir(cloneDir), "init", "-q", cloneDir); err != nil {
		return rc, err
	}
	gitDir := filepath.Join(cloneDir, ".git")
	// Where a shallow repository's history ends.
	if data, err := os.ReadFile(filepath.Join(common, "shallow")); err == nil {
		if err := os.WriteFile(filepath.Join(gitDir, "shallow"), data, 0o600); err != nil {
			return rc, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return rc, err
	}
	alt := filepath.Join(gitDir, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(strings.Join(dirs, "\n")+"\n"), 0o600); err != nil {
		return rc, err
	}

	// Step 2: the commit to start at, and the refs its history holds; each
	// remote's URL and fetch refspecs copied.
	branch, oid := "refs/heads/"+from, tip
	if tip == "" {
		if branch, oid, err = headOf(ctx, g, top); err != nil {
			return rc, err
		}
	}
	left, err := heldRefs(ctx, g, top, cloneDir, branch, oid)
	if err != nil {
		return rc, err
	}
	remotes, err := gitText(ctx, g, top, "config", "--get-regexp", `^remote\..*\.(url|pushurl|fetch)$`)
	if err != nil && !gitMissing(err) {
		return rc, err
	}
	for _, kv := range remoteSettings(remotes) {
		if _, err := gitText(ctx, g, cloneDir, "config", "--add", kv[0], kv[1]); err != nil {
			return rc, err
		}
	}

	// Step 3: HEAD as the repository's, or the branch to start from, then the
	// index from it.
	if branch != "" {
		_, err = gitText(ctx, g, cloneDir, "symbolic-ref", "HEAD", branch)
	} else {
		_, err = gitText(ctx, g, cloneDir, "update-ref", "--no-deref", "HEAD", oid)
	}
	if err != nil {
		return rc, err
	}
	if _, err := gitText(ctx, work, cloneDir, "reset", "-q"); err != nil {
		return rc, err
	}

	// Step 4: the working tree. From a branch, its tip alone. Otherwise the
	// tracked changes from the stash (which keeps deletions), and the untracked
	// files that are not ignored.
	var stash string
	if tip != "" {
		if _, err := gitText(ctx, work, cloneDir, "restore", "--source="+tip, "--worktree", "--", ":/"); err != nil {
			return rc, err
		}
	} else {
		if stash, err = gitText(ctx, g, top, "stash", "create"); err != nil {
			return rc, err
		}
		source := stash
		if source == "" {
			source = oid
		}
		if _, err := gitText(ctx, g, cloneDir, "restore", "--source="+source, "--worktree", "--", ":/"); err != nil {
			return rc, err
		}
		listed, err := g.Run(ctx, top, "ls-files", "-z", "--others", "--exclude-standard")
		if err != nil {
			return rc, err
		}
		for _, p := range strings.Split(string(listed), "\x00") {
			if p == "" {
				continue
			}
			if err := copyUntracked(top, cloneDir, p); err != nil {
				return rc, err
			}
		}
	}

	// Step 4a: the stat checks. The clone is checked out here, so its index
	// records this host's inode, device and ctime. Inside the place those differ
	// (under gVisor, or Kata's shared file system), so git would rehash every
	// file on the place's first status or add. With minimal checks git compares
	// only the whole-second mtime and size, which the bind mount keeps. The
	// refresh gives the index fresh stat data while the host's git can run.
	// Exit status 1 means some files differ, which is no failure.
	for _, kv := range [][2]string{{"core.checkStat", "minimal"}, {"core.trustctime", "false"}} {
		if _, err := gitText(ctx, g, cloneDir, "config", kv[0], kv[1]); err != nil {
			return rc, err
		}
	}
	if _, err := gitText(ctx, work, cloneDir, "update-index", "--refresh", "-q"); err != nil && !gitMissing(err) {
		return rc, err
	}

	// Step 5: the identity, hooks off, and the excludes the repository and
	// the user's global file name.
	if err := placeSettings(ctx, g, top, common, cloneDir); err != nil {
		return rc, err
	}

	// Step 6: the start state, from the clone as it now is.
	rc = ManifestRepo{Path: top, Clone: cloneDir, Objects: dirs, Stash: stash, RefsLeftOut: left}
	if tip != "" {
		rc.From = from
	}
	if rc.StartBranch, rc.StartHead, err = headOf(ctx, g, cloneDir); err != nil {
		return rc, err
	}
	if rc.StartTree, err = TreeOf(ctx, work, cloneDir); err != nil {
		return rc, err
	}
	refs, err := gitText(ctx, g, cloneDir, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return rc, err
	}
	rc.StartRefs = map[string]string{}
	for _, line := range strings.Split(refs, "\n") {
		if name, target, ok := strings.Cut(line, " "); ok {
			rc.StartRefs[name] = target
		}
	}

	// Step 7: the clone's own objects, after which it borrows none.
	wants := append(slices.Collect(maps.Values(rc.StartRefs)), rc.StartHead, rc.StartTree)
	if err := ownObjects(ctx, g, cloneDir, gitDir, wants); err != nil {
		if ctx.Err() == nil {
			err = fmt.Errorf("checkout: packing the history it starts from, of which it may lack objects (git fsck says): %w", err)
		}
		return rc, err
	}
	if err := os.Remove(alt); err != nil {
		return rc, err
	}

	// Step 8: the pins in the repository.
	if err := pinClone(ctx, g, id, &rc); err != nil {
		return rc, err
	}
	return rc, nil
}

// heldRefs makes in cloneDir, which reads the objects of the repository at top,
// the branches, remote branches and tags of that repository whose commit the
// history of oid holds, and returns the names of the rest. branch, the one the
// clone starts on or "", is made at oid whatever the repository now has it at.
func heldRefs(ctx context.Context, g *Git, top, cloneDir, branch, oid string) (left []string, err error) {
	kinds := []string{"refs/heads/", "refs/remotes/", "refs/tags/"}
	list := func(args ...string) ([]string, error) {
		out, err := gitText(ctx, g, top, append(append([]string{"for-each-ref", "--format=%(refname) %(objectname)"}, args...), kinds...)...)
		if err != nil || out == "" {
			return nil, err
		}
		return slices.DeleteFunc(strings.Split(out, "\n"), func(line string) bool {
			return branch != "" && strings.HasPrefix(line, branch+" ")
		}), nil
	}
	all, err := list()
	if err != nil {
		return nil, err
	}
	held, err := list("--merged=" + oid)
	if err != nil {
		return nil, err
	}
	var in strings.Builder
	if branch != "" {
		fmt.Fprintf(&in, "create %s %s\n", branch, oid)
	}
	for _, line := range held {
		fmt.Fprintf(&in, "create %s\n", line)
	}
	if _, err := g.RunInput(ctx, cloneDir, strings.NewReader(in.String()), "update-ref", "--stdin"); err != nil {
		return nil, err
	}
	isHeld := map[string]bool{}
	for _, line := range held {
		isHeld[line] = true
	}
	for _, line := range all {
		if !isHeld[line] {
			name, _, _ := strings.Cut(line, " ")
			left = append(left, name)
		}
	}
	return left, nil
}

// leftOutNote is the note of the refs a clone left out, "" for none. It names a few,
// a remote's branch of the name the place starts on first: that is the one git there
// is most often asked to compare with or rebase onto.
func leftOutNote(rc ManifestRepo) string {
	if len(rc.RefsLeftOut) == 0 {
		return ""
	}
	const most = 3
	var first, rest []string
	for _, ref := range rc.RefsLeftOut {
		if b := strings.TrimPrefix(rc.StartBranch, "refs/heads/"); b != "" && strings.HasPrefix(ref, "refs/remotes/") && strings.HasSuffix(ref, "/"+b) {
			first = append(first, ref)
		} else {
			rest = append(rest, ref)
		}
	}
	named := append(first, rest...)
	named = named[:min(most, len(named))]
	for i, ref := range named {
		_, named[i], _ = strings.Cut(strings.TrimPrefix(ref, "refs/"), "/")
	}
	list := strings.Join(named, ", ")
	if more := len(rc.RefsLeftOut) - len(named); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return "not in the place, since the history it starts from does not hold them, so git there cannot compare with them or rebase onto them: " + list
}

// ownObjects writes into the repository whose git directory is gitDir a pack of what the objects wants
// name and reach, read in the repository at from. The pack is kept (.keep), so
// no gc in the place drops the commits a return and a bring count from, which a
// place that rewrote its history may have no ref for.
func ownObjects(ctx context.Context, g *Git, from, gitDir string, wants []string) error {
	dir := filepath.Join(gitDir, "objects", "pack")
	// A small window: most objects are in the repository's packs, whose deltas
	// are taken as they are, and one with many loose objects packs in half the
	// time.
	names, err := g.RunInput(ctx, from, strings.NewReader(strings.Join(wants, "\n")+"\n"),
		"pack-objects", "--quiet", "--revs", "--delta-base-offset", "--window=4", filepath.Join(dir, "pack"))
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(string(names)) {
		if err := os.WriteFile(filepath.Join(dir, "pack-"+name+".keep"), nil, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// placeSettings gives the clone in cloneDir the settings every place's clone
// has: the person's identity from the repository at top, hooks off, and the
// excludes the repository (common is its git directory) and the person's global
// file name. g reads the person's own repository for them.
func placeSettings(ctx context.Context, g *Git, top, common, cloneDir string) error {
	for _, key := range []string{"user.name", "user.email"} {
		v, ok, err := configGet(ctx, g, top, key)
		if err != nil {
			return err
		}
		if ok {
			if _, err := gitText(ctx, g, cloneDir, "config", key, v); err != nil {
				return err
			}
		}
	}
	if _, err := gitText(ctx, g, cloneDir, "config", "core.hooksPath", "/dev/null"); err != nil {
		return err
	}
	excludes := []string{filepath.Join(common, "info", "exclude")}
	global, ok, err := configGet(ctx, g, top, "core.excludesFile", "--type=path")
	if err != nil {
		return err
	}
	if ok {
		excludes = append(excludes, global)
	} else if def := defaultExcludes(g.Env); def != "" {
		excludes = append(excludes, def)
	}
	if err := appendExcludes(filepath.Join(cloneDir, ".git", "info", "exclude"), excludes...); err != nil {
		return err
	}
	return nil
}

// CloneDirName is the base name of the clone directory for the repository at
// repoPath, unique among the names in taken, which it marks as taken. The name
// is the repository's base name with each character outside [A-Za-z0-9._-]
// replaced by "-", and its leading dots removed, so it is one path element and
// a valid ref component: a base name that is empty after that, such as ".", is
// "root", and one ending in ".lock" gets a "-" more. A name already taken gets
// a "-2", "-3", ... suffix. Clone's pins are keyed on the clone directory's base
// name, so callers name their clone directories with this. taken must not be
// nil.
func CloneDirName(repoPath string, taken map[string]bool) string {
	var b strings.Builder
	for _, r := range filepath.Base(repoPath) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	base := strings.TrimLeft(b.String(), ".")
	switch {
	case base == "":
		base = "root"
	case strings.HasSuffix(base, ".lock"):
		base += "-"
	}
	name := base
	for n := 2; taken[name]; n++ {
		name = base + "-" + strconv.Itoa(n)
	}
	taken[name] = true
	return name
}

// ResolveFrom checks the branch of the person's repository repo that a place
// resumes from, and returns the commit it names. It refuses a name that is not
// a branch name, and a branch the repository does not have: a resume names a
// branch that must exist before anything is made.
func ResolveFrom(ctx context.Context, g *Git, repo, branch string) (string, error) {
	if err := checkBranch(ctx, g, repo, branch); err != nil {
		return "", err
	}
	oid, err := branchTip(ctx, g, repo, branch)
	if err != nil {
		return "", err
	}
	if oid == "" {
		return "", fmt.Errorf("checkout: %s has no branch %s to resume from", repo, branch)
	}
	return oid, nil
}

// checkBranch refuses a branch name git would not take: an empty name, one
// that starts with "-", or one that fails git's check-ref-format as a branch,
// or as the ref refs/heads/<branch> (which refuses a name such as @{-1}, that
// --branch would expand). A cancelled context is returned as it is.
func checkBranch(ctx context.Context, g *Git, repo, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("checkout: %q is not a branch name", branch)
	}
	for _, args := range [][]string{{"--branch", branch}, {"refs/heads/" + branch}} {
		_, err := g.Run(ctx, repo, append([]string{"check-ref-format"}, args...)...)
		if err == nil {
			continue
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("checkout: %q is not a branch name: %w", branch, err)
	}
	return nil
}

// remoteSettings are the remote settings a clone takes from the repository, as
// "key value" pairs, from the lines of git config --get-regexp output. Each
// URL and push URL goes through redactRemote, so no credential reaches the
// clone's config. A remote whose URL or push URL redacts to "" is left out
// whole, with its fetch refspecs, so no half of it reaches the clone.
func remoteSettings(lines string) [][2]string {
	type setting struct{ key, name, value string }
	var all []setting
	dropped := map[string]bool{}
	for _, line := range strings.Split(lines, "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		// The remote's name may hold dots; its variable is the last part.
		rest := strings.TrimPrefix(key, "remote.")
		i := strings.LastIndexByte(rest, '.')
		if i < 0 {
			continue
		}
		name, variable := rest[:i], rest[i+1:]
		if variable == "url" || variable == "pushurl" {
			value = redactRemote(value)
			if value == "" {
				dropped[name] = true
			}
		}
		all = append(all, setting{key: key, name: name, value: value})
	}
	var out [][2]string
	for _, s := range all {
		if dropped[s.name] {
			continue
		}
		out = append(out, [2]string{s.key, s.value})
	}
	return out
}

// checkID refuses an id that cannot name one place's pins: an empty one, or
// one that is not a single path element, so a prefix match in the person's
// repository reaches only that place's pins.
func checkID(id string) error {
	if id == "" || id == "." || id == ".." || id != filepath.Base(id) {
		return fmt.Errorf("checkout: the place id %q is not one name", id)
	}
	return nil
}

// gitText runs git in dir and returns its output, trimmed.
func gitText(ctx context.Context, g *Git, dir string, args ...string) (string, error) {
	return gitTextWith(ctx, g, dir, nil, args...)
}

// gitTextWith is gitText with env added to the call's environment, as RunWith
// adds it.
func gitTextWith(ctx context.Context, g *Git, dir string, env []string, args ...string) (string, error) {
	out, err := g.RunWith(ctx, dir, env, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// repoTop is the top level of the working tree repo is in, which must be repo
// itself.
func repoTop(ctx context.Context, g *Git, repo string) (string, error) {
	top, err := gitText(ctx, g, repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if resolved != top {
		return "", fmt.Errorf("checkout: %s is not the top level of its working tree (that is %s): clone the top level", repo, top)
	}
	return top, nil
}

// objectDirs is the object directories a repository with the common git
// directory common borrows: its own, then each directory its alternates name,
// followed the same way, each once, in order. An alternate that is missing is
// an error.
func objectDirs(common string) ([]string, error) {
	var dirs []string
	seen := map[string]bool{}
	var walk func(dir string) error
	walk = func(dir string) error {
		dir = filepath.Clean(dir)
		if seen[dir] {
			return nil
		}
		seen[dir] = true
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("checkout: it borrows objects from %s, which is not a directory", dir)
		}
		dirs = append(dirs, dir)
		alts, err := os.ReadFile(filepath.Join(dir, "info", "alternates"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(alts), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if !filepath.IsAbs(line) {
				line = filepath.Join(dir, line)
			}
			if err := walk(line); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(filepath.Join(common, "objects")); err != nil {
		return nil, err
	}
	return dirs, nil
}

// headOf is dir's HEAD: the branch it names, "" when detached, and the commit
// it names.
func headOf(ctx context.Context, g *Git, dir string) (branch, oid string, err error) {
	ref, err := gitText(ctx, g, dir, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return "", "", err
	}
	oid, err = gitText(ctx, g, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	if strings.HasPrefix(ref, "refs/heads/") {
		branch = ref
	}
	return branch, oid, nil
}

// branchTip is the commit refs/heads/branch names in repo. It is "" when branch
// is "" or the repository has no such branch.
func branchTip(ctx context.Context, g *Git, repo, branch string) (string, error) {
	if branch == "" {
		return "", nil
	}
	oid, err := gitText(ctx, g, repo, "rev-parse", "-q", "--verify", "refs/heads/"+branch)
	if gitMissing(err) {
		return "", nil
	}
	return oid, err
}

// configGet is dir's git config value of key, read with opts (such as
// --type=path); ok is false when the key is unset.
func configGet(ctx context.Context, g *Git, dir, key string, opts ...string) (value string, ok bool, err error) {
	value, err = gitText(ctx, g, dir, append(append([]string{"config"}, opts...), "--get", key)...)
	if gitMissing(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// borrowedDirs is the object directories the repository at top borrows, in the
// order objectDirs lists them, as Clone records them.
func borrowedDirs(ctx context.Context, g *Git, top string) ([]string, error) {
	common, err := gitText(ctx, g, top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	return objectDirs(common)
}

// defaultExcludes is the global ignore file git reads when core.excludesFile is
// unset: $XDG_CONFIG_HOME/git/ignore, or $HOME/.config/git/ignore when
// XDG_CONFIG_HOME is unset or empty, as git takes it. It reads env, the
// runner's environment, and is "" when neither HOME nor XDG_CONFIG_HOME is set.
// The file need not exist; appendExcludes skips one that does not.
func defaultExcludes(env []string) string {
	dir := envValue(env, "XDG_CONFIG_HOME")
	if dir == "" {
		home := envValue(env, "HOME")
		if home == "" {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "git", "ignore")
}

// envValue is the value of name in env, "" when it is unset. As the process
// takes it, the last entry for a name wins.
func envValue(env []string, name string) string {
	value := ""
	for _, kv := range env {
		if n, v, ok := strings.Cut(kv, "="); ok && n == name {
			value = v
		}
	}
	return value
}

// appendExcludes appends the patterns of each of srcs to the exclude file at
// to. A source that is absent or cannot be read is skipped.
func appendExcludes(to string, srcs ...string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(to, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	for _, src := range srcs {
		data, rerr := os.ReadFile(src)
		if rerr != nil {
			continue
		}
		if len(data) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		if _, err = f.Write(data); err != nil {
			break
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// copyUntrackedHook runs in copyUntracked between its check of a file's parent
// directories and its open of the file. It does nothing outside the tests,
// which set it to swap a directory for a link in that window.
var copyUntrackedHook = func() {}

// copyUntracked copies the untracked file rel from the working tree at from to
// the clone at to. A regular file keeps its mode, and a symbolic link is made
// again as a link to the same target, never followed. A directory (a nested
// repository) and any other kind of file are not copied. A parent of rel that
// is a symbolic link, or not a directory, is an error: it is never followed,
// on either side. Both trees are opened as os.Root, and every step is taken
// through the root, so a parent swapped for a link after its check cannot lead
// the copy out of its tree.
func copyUntracked(from, to, rel string) error {
	src, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := realDirs(src, filepath.Dir(rel), false); err != nil {
		return err
	}
	copyUntrackedHook()
	fi, err := src.Lstat(rel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() && fi.Mode()&fs.ModeSymlink == 0 {
		return nil
	}
	if err := realDirs(dst, filepath.Dir(rel), true); err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		target, err := src.Readlink(rel)
		if err != nil {
			return err
		}
		return dst.Symlink(target, rel)
	}
	return copyRootFile(src, dst, rel, fi.Mode().Perm())
}

// realDirs checks that each directory of rel under root is a real directory,
// not a symbolic link, creating the missing ones when create is set. It never
// follows a link: each check is on the directory alone, and a root refuses a
// path that would leave its tree.
func realDirs(root *os.Root, rel string, create bool) error {
	cur := ""
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := root.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) && create {
			if err := root.Mkdir(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("checkout: %s is not a real directory; it is not followed", filepath.Join(root.Name(), cur))
		}
	}
	return nil
}

// copyRootFile copies the regular file rel from the root src to rel in the root
// dst, which must not exist, and gives it perm whatever the umask.
func copyRootFile(src, dst *os.Root, rel string, perm fs.FileMode) error {
	in, err := src.Open(rel)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return dst.Chmod(rel, perm)
}

// copyFile copies the regular file src to dst, which must not exist, and gives
// it perm whatever the umask.
func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}

// TreeOf writes the tree of dir's working tree as a commit would record it,
// through a temporary index (GIT_INDEX_FILE): add -A, write-tree. It leaves
// dir's own index untouched. The temporary index starts as a copy of dir's own,
// whose stat data lets add -A skip the files that did not change; one read from
// HEAD has none, and add -A would hash every file in the tree. Where the copy
// cannot serve (no index yet, or a split index whose shared part lives beside
// the original), it starts from HEAD. TreeOf is TreeOfWith with no gitlinks.
func TreeOf(ctx context.Context, g *Git, dir string) (string, error) {
	return TreeOfWith(ctx, g, dir, nil)
}

// TreeOfWith is TreeOf with gitlinks: each path of gitlinks, relative to dir,
// is set in the temporary index to a gitlink (mode 160000) at the commit it
// names, after add -A and before write-tree. A place mounts a nested
// repository's own clone at its path, so the superproject's add -A in the place
// sees a gitlink at that clone's HEAD, not at the commit the superproject
// records. Passing the nested clone's start head gives the tree the place's
// idle state has. A path that is not a local, clean path other than "." is
// refused. With nil gitlinks, TreeOfWith is TreeOf.
func TreeOfWith(ctx context.Context, g *Git, dir string, gitlinks map[string]string) (string, error) {
	return treeOfWithEnv(ctx, g, dir, gitlinks, nil)
}

// treeOfWithEnv is TreeOfWith with extra added to each git call's environment,
// such as the object directories an rw place's start tree is written into. The
// temporary index is named by GIT_INDEX_FILE in every call.
func treeOfWithEnv(ctx context.Context, g *Git, dir string, gitlinks map[string]string, extra []string) (string, error) {
	for _, path := range slices.Sorted(maps.Keys(gitlinks)) {
		if path == "." || !filepath.IsLocal(path) || filepath.Clean(path) != path {
			return "", fmt.Errorf("checkout: gitlink %q is not a local, clean path in the tree", path)
		}
	}
	tmp, err := os.MkdirTemp("", "checkout-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	env := append(slices.Clone(extra), "GIT_INDEX_FILE="+index)
	if own, err := gitText(ctx, g, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"); err == nil {
		if copyFile(own, index, 0o600) == nil {
			if !flagged(ctx, g, dir, env) {
				if _, err := gitTextWith(ctx, g, dir, env, "add", "-A"); err == nil {
					return writeTreeWith(ctx, g, dir, env, gitlinks)
				}
			}
			os.Remove(index)
		}
	}
	if _, err := gitTextWith(ctx, g, dir, env, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := gitTextWith(ctx, g, dir, env, "add", "-A"); err != nil {
		return "", err
	}
	return writeTreeWith(ctx, g, dir, env, gitlinks)
}

// writeTreeWith sets each gitlink in the index env names, in path order, and
// writes the index as a tree. A gitlink is set with update-index --cacheinfo
// at mode 160000, which needs no object for the commit it names.
func writeTreeWith(ctx context.Context, g *Git, dir string, env []string, gitlinks map[string]string) (string, error) {
	for _, path := range slices.Sorted(maps.Keys(gitlinks)) {
		if _, err := gitTextWith(ctx, g, dir, env, "update-index", "--add", "--cacheinfo", "160000", gitlinks[path], path); err != nil {
			return "", err
		}
	}
	return gitTextWith(ctx, g, dir, env, "write-tree")
}

// flagged reports whether the index env names marks an entry assume-unchanged
// or skip-worktree, which add -A would honour and so leave that file's changes
// out of the tree; an index it cannot list counts as flagged.
func flagged(ctx context.Context, g *Git, dir string, env []string) bool {
	listed, err := gitTextWith(ctx, g, dir, env, "ls-files", "-v")
	if err != nil {
		return true
	}
	for _, line := range strings.Split(listed, "\n") {
		if line == "" {
			continue
		}
		if tag := line[0]; tag == 'S' || (tag >= 'a' && tag <= 'z') {
			return true
		}
	}
	return false
}

// pinRefs are the start and stash pins of the clone in cloneDir:
// refs/workspace-pin/<id>/<clone directory's name>/start and .../stash, unique
// within the place.
func pinRefs(id, cloneDir string) [2]string {
	prefix := "refs/workspace-pin/" + id + "/" + filepath.Base(cloneDir) + "/"
	return [2]string{prefix + "start", prefix + "stash"}
}

// pinClone pins, in the repository of rc, what the pin repository and the
// repositories that hold the work of the place id's clone borrow: its start head and, when the person had tracked changes, their stash, so no gc
// prunes them. Worktrees of one repository share its refs, so each clone's pins are
// under its own directory's name. It records the pins in rc.
func pinClone(ctx context.Context, g *Git, id string, rc *ManifestRepo) error {
	refs := pinRefs(id, rc.Clone)
	for i, target := range []string{rc.StartHead, rc.Stash} {
		if i > 0 && target == "" {
			continue
		}
		if _, err := gitText(ctx, g, rc.Path, "update-ref", refs[i], target); err != nil {
			return err
		}
		rc.Pins = append(rc.Pins, refs[i])
	}
	return nil
}

// unpinPlace deletes the pins of the place id in every repository it cloned, once
// nothing it keeps borrows from them.
func unpinPlace(ctx context.Context, g *Git, id string, mf Manifest) error {
	var errs []error
	for _, mr := range mf.Repos {
		if mr.Clone != "" {
			errs = append(errs, Unpin(ctx, g, mr.Path, id))
		}
	}
	return errors.Join(errs...)
}

// Unpin deletes the refs/workspace-pin/<id>/ pins in repo, which keep what a
// place's repositories on the host borrow from being pruned. Worktrees of one repository share
// these refs, so it must not run for two of them at once. A repository that is
// gone, or is no longer a git repository, has no pins to delete: it counts as
// unpinned, so the place that pinned it can still be removed.
func Unpin(ctx context.Context, g *Git, repo, id string) error {
	if err := checkID(id); err != nil {
		return err
	}
	gone, err := notARepo(ctx, g, repo)
	if err != nil {
		return err
	}
	if gone {
		return nil
	}
	refs, err := gitText(ctx, g, repo, "for-each-ref", "--format=%(refname)", "refs/workspace-pin/"+id+"/")
	if err != nil {
		return err
	}
	for _, ref := range strings.Fields(refs) {
		if _, err := gitText(ctx, g, repo, "update-ref", "-d", ref); err != nil {
			return err
		}
	}
	return nil
}

// notARepo is whether repo is gone: its path does not exist, or git finds no
// repository at it. A git failure that is the context's own end is an error, not
// an answer.
func notARepo(ctx context.Context, g *Git, repo string) (bool, error) {
	if _, err := os.Stat(repo); errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if _, err := gitText(ctx, g, repo, "rev-parse", "--git-dir"); err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}
