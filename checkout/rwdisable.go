package checkout

// The return's disable scan. Before host git runs in the person's repositories,
// the return finds each git entry the session made and disables it with one
// rename, so git never opens a repository the agent wrote (its hooks and config
// are the agent's). The plan (rwplan.go) records what the person had; the scan
// finds what is not recorded. It walks every directory under the root, without
// following a link to a directory and without a bound on the entries it reads,
// and it runs no git. The design is docs/checkout.md, "Return in rw mode".

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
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
		ents, err := os.ReadDir(dir)
		if err != nil {
			notes = append(notes, fmt.Sprintf("checkout: not searched: %q: %v", dir, err))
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
						notes = append(notes, fmt.Sprintf("checkout: %s is a git directory with no HEAD, so git cannot open it as a repository; not disabled: no HEAD", gitRel))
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

// replaceNote puts note in place of notes[idx], the note a disable recorded before
// its rename. A note already elsewhere in the list is not repeated, so the entry
// at idx goes instead.
func replaceNote(notes []string, idx int, note string) []string {
	if j := slices.Index(notes, note); j >= 0 && j != idx {
		return slices.Delete(notes, idx, idx+1)
	}
	notes[idx] = note
	return notes
}
