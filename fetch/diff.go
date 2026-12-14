package fetch

import (
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Diff is one copied file's difference from its content at HEAD.
type Diff struct {
	// Path is the file's path, relative to the project's root.
	Path string
	// Changed is how many lines the difference removes or adds, in all.
	Changed int
	// Text is the difference, one line per changed line: "-" for a line HEAD has
	// and the copy does not, "+" for the reverse, with control characters shown
	// as escapes (see Show). Text is at most maxDiffLines lines and maxDiffBytes
	// bytes; empty when the file is unchanged.
	Text string
	// Truncated is whether the difference is longer than Text, which is then
	// its first lines only.
	Truncated bool
	// Full, when Truncated, is the file in the work directory that holds the
	// whole difference, the same escapes as Text.
	Full string
}

// The bounds of a Diff's Text, and of the line table a difference builds.
const (
	maxDiffLines = 100
	maxDiffBytes = 8 << 10
	// maxDiffCells bounds the line table a difference builds for the lines
	// between a file's common prefix and suffix. Past it, the hunk is listed
	// as all its old lines removed and all its new lines added: still the whole
	// difference, though not the shortest.
	maxDiffCells = 4 << 20
)

// lineDiff is the line difference of old and cur, as all of it: each line only
// old has, marked "-", and each only cur has, marked "+", one per line, with
// control characters shown as escapes. It returns how many such lines there
// are. The common prefix and suffix are not compared, so a line appended to a
// long file is a one-line difference.
func lineDiff(old, cur []byte) (int, string) {
	a := splitLines(old)
	b := splitLines(cur)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	a = a[pre : len(a)-suf]
	b = b[pre : len(b)-suf]
	var out strings.Builder
	changed := 0
	mark := func(sign byte, line string) {
		changed++
		out.WriteByte(sign)
		out.WriteString(Show(line))
		out.WriteByte('\n')
	}
	if len(a)*len(b) > maxDiffCells {
		for _, l := range a {
			mark('-', l)
		}
		for _, l := range b {
			mark('+', l)
		}
		return changed, out.String()
	}
	w := len(b) + 1
	// lcs[i*w+j] is the length of the longest common subsequence of a[i:] and b[j:].
	lcs := make([]int32, (len(a)+1)*w)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i*w+j] = lcs[(i+1)*w+j+1] + 1
			} else {
				lcs[i*w+j] = max(lcs[(i+1)*w+j], lcs[i*w+j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i++
			j++
		case j < len(b) && (i == len(a) || lcs[i*w+j+1] > lcs[(i+1)*w+j]):
			mark('+', b[j])
			j++
		default:
			mark('-', a[i])
			i++
		}
	}
	return changed, out.String()
}

// splitLines is b's lines, without their line ends. An empty b has none.
func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// clipDiff returns the first maxDiffLines lines of all, and at most maxDiffBytes
// of them, cut at a line end when one falls within the limit. It reports whether
// all was cut.
func clipDiff(all string) (string, bool) {
	end := 0
	for n := 0; n < maxDiffLines && end < len(all); n++ {
		i := strings.IndexByte(all[end:], '\n')
		if i < 0 {
			end = len(all)
		} else {
			end += i + 1
		}
	}
	if end > maxDiffBytes {
		end = maxDiffBytes
		if i := strings.LastIndexByte(all[:end], '\n'); i >= 0 {
			end = i + 1
		} else {
			// No line end in the window: cut before a character that is cut in two.
			for end > 0 && !utf8.RuneStart(all[end]) {
				end--
			}
		}
	}
	return all[:end], end < len(all)
}

// diffFileName is rel as a file name in the work directory: every byte that is
// not a letter, a digit, '.', '-' or '_' becomes '_'.
func diffFileName(rel string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, rel)
}

// writeNewFile writes b to the new file name, mode 0600. It fails when name
// exists, so that one difference never overwrites another.
func writeNewFile(name string, b []byte) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// Show returns s with its control characters shown as escapes rather than
// removed, so that what a person reads is what the fetch wrote. A newline and a
// tab stay. Every other control character, DEL, the format and line-separator
// characters (which can hide or reorder text on a screen), and each byte of
// invalid UTF-8 become \xNN, or \u{NNNN} above 0xFF.
//
// Paths, add entries and command output that reach a person go through Show:
// a name or a line that a fetch or a project made can hide text, or move the
// cursor, when it is printed raw.
func Show(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == '\n' || c == '\t' || (c >= 0x20 && c != 0x7f) {
				b.WriteByte(c)
			} else {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, c)
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			if r <= 0xFF {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				fmt.Fprintf(&b, `\u{%04x}`, r)
			}
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}
