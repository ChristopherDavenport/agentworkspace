package checkout

// The return's disable scan. Before host git runs in the person's repositories,
// the return finds each git entry the session made and disables it with one
// rename, so git never opens a repository the agent wrote (its hooks and config
// are the agent's). The plan (rwplan.go) records what the person had; the scan
// finds what is not recorded. It walks every directory under the root, without
// following a link to a directory and without a bound on the entries it reads,
// and it runs no git. The design is docs/checkout.md, "Return in rw mode".

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// disableCandidate is a git entry the scan found, and the rename that disables it.
type disableCandidate struct {
	// repo is the directory the entry belongs to, relative to the root. A note
	// names it when the rename fails.
	repo string
	// entry is the git entry, relative to the root: a/.git, or a bare directory a/b.
	entry string
	// from and to are the paths renamed, relative to the root, and to is from
	// with the tag appended. For a .git directory it is the HEAD inside it; for
	// any other entry, and for a bare directory, it is the entry itself.
	from, to string
	// bare is whether the candidate is a bare-looking directory's HEAD (bareLike),
	// not a .git entry's.
	bare bool
}

// bareLike is whether a directory whose entries are ents looks like a bare
// repository: it has a HEAD of any type, and either a commondir, or both objects
// and refs, of any type. It is the one test of that look, shared by the disable
// scan at a return and by Make's record of the directories that have it.
func bareLike(ents map[string]fs.DirEntry) bool {
	_, hasHEAD := ents["HEAD"]
	_, hasCommondir := ents["commondir"]
	_, hasObjects := ents["objects"]
	_, hasRefs := ents["refs"]
	return hasHEAD && (hasCommondir || (hasObjects && hasRefs))
}

// recordedGitPaths is the set of the plan's recorded git paths, relative to the
// root, which a scan does not enter.
func recordedGitPaths(ids []GitIdentity) map[string]bool {
	recorded := map[string]bool{}
	for _, gi := range ids {
		recorded[gi.Path] = true
	}
	return recorded
}

// rwStartBareLike is the StartBareLike a place made from plan records: the
// directories of location that bareLike finds and that are not recorded git
// directories, sorted, relative to location. Make records them, and a return's
// disable scan does not rename their HEAD.
func rwStartBareLike(location string, plan RWPlan) []string {
	cands, _ := scanForDisable(location, recordedGitPaths(plan.Identity), "", nil)
	var out []string
	for _, c := range cands {
		if c.bare {
			out = append(out, c.repo)
		}
	}
	slices.Sort(out)
	return out
}

// scanForDisable walks the tree at root and returns the git entries the plan did
// not record (recorded holds the plan's paths, relative to root), each with the
// rename that disables it under tag, and the notes of what it could not search
// or did not disable. Nothing is renamed here.
//
// At each directory D that is not recorded (a recorded git directory and its
// internals are not entered):
//   - a .git entry of any type that is not recorded is a candidate. A .git
//     directory is disabled by its HEAD, of any type; a .git directory with no
//     HEAD is noted, not renamed, unless an earlier return disabled its HEAD. Any
//     other .git (a file, link or other entry) is disabled by its own name.
//   - D itself is a candidate bare repository when bareLike finds it and D is not
//     in startBare (the place's StartBareLike: a directory the person's tree had
//     at Make); its HEAD is renamed. This is checked on its own, so it runs even
//     when D's .git matched. A directory named .git is not checked, since its
//     parent's .git check already names it.
//
// Every directory entry is entered, except the recorded ones, startBare ones
// included; a link is not, since it is not a directory to ReadDir. A directory
// that cannot be read is noted and not entered further. Entries named with the
// disabled tag are not candidates.
func scanForDisable(root string, recorded map[string]bool, tag string, startBare map[string]bool) ([]disableCandidate, []string) {
	var cands []disableCandidate
	var notes []string
	queue := []string{"."}
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]
		if recorded[rel] {
			continue // a planned git directory, and its internals, are not searched
		}
		dir := filepath.Join(root, filepath.FromSlash(rel))
		// The directory is read as it is; a mode that blocks the read is lifted for it.
		ents, err := os.ReadDir(dir)
		if err != nil {
			err = withDirUnlocked(root, dir, func() error {
				var rerr error
				ents, rerr = os.ReadDir(dir)
				return rerr
			})
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("checkout: not searched: %s: %s", shellQuote(dir), strconv.Quote(err.Error())))
			continue
		}
		byName := map[string]fs.DirEntry{}
		for _, e := range ents {
			byName[e.Name()] = e
		}
		if e, ok := byName[".git"]; ok && !recorded[joinRel(rel, ".git")] {
			gitRel := joinRel(rel, ".git")
			if !e.IsDir() {
				cands = append(cands, disableCandidate{repo: rel, entry: gitRel, from: gitRel, to: gitRel + tag})
			} else {
				head := joinRel(gitRel, "HEAD")
				_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(head)))
				switch {
				case errors.Is(err, fs.ErrNotExist):
					// No HEAD: git cannot open it. An earlier return that disabled
					// its HEAD leaves the renamed HEAD beside it, and says nothing.
					if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(head+tag))); err != nil {
						notes = append(notes, fmt.Sprintf("checkout: %s is a git directory with no HEAD, so git cannot open it as a repository; not disabled: no HEAD", shellQuote(gitRel)))
					}
				default:
					cands = append(cands, disableCandidate{repo: rel, entry: gitRel, from: head, to: head + tag})
				}
			}
		}
		if path.Base(rel) != ".git" && bareLike(byName) && !startBare[rel] {
			head := joinRel(rel, "HEAD")
			cands = append(cands, disableCandidate{repo: rel, entry: rel, from: head, to: head + tag, bare: true})
		}
		for _, e := range ents {
			if e.IsDir() && !recorded[joinRel(rel, e.Name())] {
				queue = append(queue, joinRel(rel, e.Name()))
			}
		}
	}
	return cands, notes
}

// withDirUnlocked runs fn with dir, and each directory from base down to dir,
// readable, writable and searchable by their owner, so a read or a rename under
// dir is not blocked by a mode on the way. A directory that is a real directory
// (not a link) owned by this process, whose mode lacks some of that, is raised
// for fn and restored after it, also when fn fails. A directory that is not so,
// or whose chmod fails, is left as it is, and fn's own error says what its mode
// blocked. A link is never chmodded: each directory came from a walk that does
// not follow one. base must hold dir.
func withDirUnlocked(base, dir string, fn func() error) error {
	rel, err := filepath.Rel(base, dir)
	if err != nil {
		return fn()
	}
	paths := []string{base}
	if rel != "." {
		cur := base
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			cur = filepath.Join(cur, part)
			paths = append(paths, cur)
		}
	}
	type saved struct {
		path string
		mode fs.FileMode
	}
	var undo []saved
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() || !ownedByUs(fi) || fi.Mode().Perm()&0o700 == 0o700 {
			continue
		}
		if err := os.Chmod(p, fi.Mode()|0o700); err != nil {
			continue
		}
		undo = append(undo, saved{p, fi.Mode()})
	}
	err = fn()
	for i := len(undo) - 1; i >= 0; i-- {
		if rerr := os.Chmod(undo[i].path, undo[i].mode); rerr != nil {
			err = errors.Join(err, fmt.Errorf("restore the mode of %s: %w", shellQuote(undo[i].path), rerr))
		}
	}
	return err
}

// disableNameTries is how many random names a disable tries for one entry after
// the base name is taken, and again when a rename finds its name taken.
const disableNameTries = 16

// randomBytes fills b with random bytes. A test replaces it to force a name.
var randomBytes = func(b []byte) error {
	_, err := rand.Read(b)
	return err
}

// randomDisabledName is base with "-" and 16 random hex characters after it.
func randomDisabledName(base string) (string, error) {
	var b [8]byte
	if err := randomBytes(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%x", base, b[:]), nil
}

// nameFree is whether location holds nothing at name. It is checked with Lstat,
// so a link of that name is taken too.
func nameFree(location, name string) (bool, error) {
	_, err := os.Lstat(filepath.Join(location, filepath.FromSlash(name)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, nil
}

// freeDisabledName is base when location does not hold it. Otherwise it is base
// with 16 random hex characters after "-" that location does not hold, tried up
// to disableNameTries times, so a name that a person or the agent took in
// advance does not stop the disable. A race between the check and the rename is
// accepted, and renameDisabled answers one that is lost. The check and the rename
// use the path, not an os.Root: a root walks each component with read permission,
// which a directory on the way may not have.
func freeDisabledName(location, base string) (string, error) {
	free, err := nameFree(location, base)
	if err != nil {
		return "", err
	}
	if free {
		return base, nil
	}
	for range disableNameTries {
		name, err := randomDisabledName(base)
		if err != nil {
			return "", err
		}
		free, err := nameFree(location, name)
		if err != nil {
			return "", err
		}
		if free {
			return name, nil
		}
	}
	return "", fmt.Errorf("no free name for %s: %s and %d random names are taken", base, base, disableNameTries)
}

// renameDisabled renames from to name, a path relative to location, which the
// planned name freeDisabledName chose. A rename that fails because the name is
// taken (fs.ErrExist: EEXIST, and ENOTEMPTY for a directory) is tried again with
// a fresh random name from base, up to disableNameTries times. It returns the name
// renamed to, and any other rename failure as it is.
func renameDisabled(location, from, base, name string) (string, error) {
	for try := 0; ; try++ {
		err := os.Rename(from, filepath.Join(location, filepath.FromSlash(name)))
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, fs.ErrExist) || try >= disableNameTries {
			return "", err
		}
		next, rerr := randomDisabledName(base)
		if rerr != nil {
			return "", errors.Join(err, rerr)
		}
		name = next
	}
}

// disableOK is the note of a git entry the session made that is disabled: the
// mv that restores it, from the disabled name to the entry. Paths are quoted.
func disableOK(entry, from, to string) string {
	return fmt.Sprintf("checkout: %s is a git entry the session made, so it is disabled; to restore it, run: mv %s %s", shellQuote(entry), shellQuote(to), shellQuote(from))
}

// disableFailed is the note of a git entry the session made that could not be
// disabled. The error text is quoted, so no control character reaches a note.
func disableFailed(location string, c disableCandidate, err error) string {
	repo := filepath.Join(location, filepath.FromSlash(c.repo))
	return fmt.Sprintf("checkout: %s is a git entry the session made that could not be disabled (%s): git must not be run in %s", shellQuote(c.entry), strconv.Quote(err.Error()), shellQuote(repo))
}

// entryKind is the kind of the entry at p, read with Lstat: a directory, a
// regular file, a link, another kind, or missing.
func entryKind(p string) string {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case err != nil:
		return "unknown"
	case fi.Mode().IsDir():
		return "dir"
	case fi.Mode().IsRegular():
		return "file"
	case fi.Mode()&fs.ModeSymlink != 0:
		return "link"
	default:
		return "other"
	}
}

// bareState is the state of the bare-looking directory at rel under loc: the kinds
// of its HEAD, objects and refs, and HEAD's content when it is a plain file of a
// HEAD's size, read as data. Make records it, and a return compares it, so a
// directory the person had at Make that the session changed is noted.
func bareState(loc, rel string) string {
	var b strings.Builder
	for _, name := range []string{"HEAD", "objects", "refs"} {
		fmt.Fprintf(&b, "%s=%s;", name, entryKind(filepath.Join(loc, filepath.FromSlash(rel), name)))
	}
	data, err := readPlaceFile(loc, rel+"/HEAD", maxPlaceHead)
	if err != nil {
		fmt.Fprintf(&b, "content=%s", strconv.Quote(err.Error()))
	} else {
		fmt.Fprintf(&b, "content=%s", strconv.Quote(string(data)))
	}
	return b.String()
}

// rwStartBareState is bareState for each of paths, keyed by path: the state Make
// records with the StartBareLike it made. Nil when there are none.
func rwStartBareState(location string, paths []string) map[string]string {
	if len(paths) == 0 {
		return nil
	}
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		out[p] = bareState(location, p)
	}
	return out
}

// startBareChanges is a note for each StartBareLike directory whose state differs
// from the one Make recorded. A place made before the state was kept has none, so
// it is not checked. Such a directory is not disabled, so the note says it is
// changed and left as it is.
func startBareChanges(loc string, mf Manifest) []string {
	var out []string
	for _, p := range mf.StartBareLike {
		want, ok := mf.StartBareState[p]
		if !ok || bareState(loc, p) == want {
			continue
		}
		out = append(out, fmt.Sprintf("checkout: %s is a bare-looking directory the place started with, whose HEAD, objects or refs changed since the place was made; it is changed and not disabled: git must not be run in %s", shellQuote(p), shellQuote(filepath.Join(loc, filepath.FromSlash(p)))))
	}
	return out
}

// shellPlain are the characters a word may hold unquoted in a note's mv.
const shellPlain = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./:@%+=,"

// shellQuote quotes s as one word for bash, so the mv a note gives names each
// path as it is. A word of plain characters is left as it is. Otherwise it is
// single-quoted, each quote closed, escaped and reopened; a word holding a
// control character, or bytes that are not UTF-8, is ANSI-C quoted, $'...',
// with \n, \t, \\, \' and \xHH for the rest.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	plain := true
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(shellPlain, s[i]) < 0 {
			plain = false
			break
		}
	}
	if plain {
		return s
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return ansiQuote(s)
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ansiQuote is s in bash's $'...' form: bytes that are not UTF-8, and control
// characters, are \xHH; a newline, a tab, a backslash and a quote are their
// escapes; any other character is written as it is.
func ansiQuote(s string) string {
	var b strings.Builder
	b.WriteString("$'")
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\'':
			b.WriteString(`\'`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteString("'")
	return b.String()
}

// appendNote appends note to notes unless it is there already.
func appendNote(notes []string, note string) []string {
	if slices.Contains(notes, note) {
		return notes
	}
	return append(notes, note)
}
