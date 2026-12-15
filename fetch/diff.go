package fetch

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"slices"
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
	// Text is the difference as unified hunks: each run of changed lines, "-" for
	// a line HEAD has and the copy does not, "+" for the reverse, with
	// diffContext unchanged lines either side and an "@@ -a,b +c,d @@" header,
	// control characters shown as escapes (see Show). Text is at most
	// maxDiffLines lines and maxDiffBytes bytes; empty when the file is unchanged.
	Text string
	// Truncated is whether the difference is longer than Text, which is then
	// its first lines only.
	Truncated bool
	// Full, when Truncated, is the file in the work directory that holds the
	// whole difference, the same escapes as Text.
	Full string
}

// DiffText is the difference of old and cur as unified hunks, with control
// characters shown as escapes (see Show), whole: unlike a Diff's Text it is not
// bounded, so a caller bounds it. It is "" when the two are equal.
func DiffText(old, cur []byte) string {
	if bytes.Equal(old, cur) {
		return ""
	}
	_, text := lineDiff(old, cur)
	return text
}

// The bounds of a Diff's Text, and of the search a difference makes.
const (
	maxDiffLines = 100
	maxDiffBytes = 8 << 10
	// maxDiffEdits is how many lines a difference may remove and add in all
	// before the shortest-script search gives up. Past it, the middle of the
	// difference is listed whole: all its old lines removed, then all its new
	// lines added. That is still the whole difference, though not the shortest.
	maxDiffEdits = 2000
	// maxDiffWork bounds the steps the search takes, so that a difference with
	// many small edits is not searched for long.
	maxDiffWork = 10 << 20
	// diffContext is how many unchanged lines a hunk shows on each side of its
	// changes.
	diffContext = 3
)

// diffLine is one line of a difference: op is ' ' for a line both files have,
// '-' for a line only the old file has and '+' for a line only the new one has.
type diffLine struct {
	op   byte
	text string
}

// lineDiff is the line difference of old and cur as unified hunks, with control
// characters shown as escapes (see Show). It returns how many lines are removed
// or added in all, and the text. The common prefix and suffix are compared
// first, so a line appended to a long file is one short hunk. The shortest edit
// script is Myers' O(ND) search over the lines between them; past maxDiffEdits
// or maxDiffWork, the middle is listed whole instead (see maxDiffEdits).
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
	lines := make([]diffLine, 0, len(a)+len(b))
	for _, l := range a[:pre] {
		lines = append(lines, diffLine{' ', l})
	}
	midA, midB := a[pre:len(a)-suf], b[pre:len(b)-suf]
	if ops, ok := myersScript(midA, midB, maxDiffEdits, maxDiffWork); ok {
		i, j := 0, 0
		for _, op := range ops {
			switch op {
			case ' ':
				lines = append(lines, diffLine{' ', midA[i]})
				i++
				j++
			case '-':
				lines = append(lines, diffLine{'-', midA[i]})
				i++
			case '+':
				lines = append(lines, diffLine{'+', midB[j]})
				j++
			}
		}
	} else {
		for _, l := range midA {
			lines = append(lines, diffLine{'-', l})
		}
		for _, l := range midB {
			lines = append(lines, diffLine{'+', l})
		}
	}
	for _, l := range a[len(a)-suf:] {
		lines = append(lines, diffLine{' ', l})
	}
	return hunks(lines)
}

// myersScript returns the shortest edit script that turns a into b, one byte per
// step in order: ' ' for a line both have, '-' for a line only a has, '+' for a
// line only b has. It is Myers' greedy O(ND) search. It gives up, reporting
// false, when the script would take more than maxEdits edits or the search more
// than maxWork steps.
func myersScript(a, b []string, maxEdits, maxWork int) ([]byte, bool) {
	n, m := len(a), len(b)
	off := maxEdits + 1 // v[off+k] is the furthest x reached on diagonal k
	v := make([]int32, 2*maxEdits+3)
	// trace[d] is v on diagonals -d-1 to d+1, as it stands before step d.
	var trace [][]int32
	work := 0
	for d := 0; d <= maxEdits; d++ {
		snap := make([]int32, 2*d+3)
		copy(snap, v[off-d-1:off+d+2])
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = int(v[off+k+1]) // down: a line only b has
			} else {
				x = int(v[off+k-1]) + 1 // right: a line only a has
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
				work++
			}
			work++
			if work > maxWork {
				return nil, false
			}
			v[off+k] = int32(x)
			if x >= n && y >= m {
				return backtrack(trace, n, m), true
			}
		}
	}
	return nil, false
}

// backtrack returns the script that the search's trace leads to from the start
// to (n, m), in order.
func backtrack(trace [][]int32, n, m int) []byte {
	var rev []byte
	x, y := n, m
	for d := len(trace) - 1; d >= 0; d-- {
		snap := trace[d]
		at := func(k int) int { return int(snap[k+d+1]) }
		k := x - y
		prevK := k - 1
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			prevK = k + 1
		}
		prevX := at(prevK)
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			rev = append(rev, ' ')
			x--
			y--
		}
		if d > 0 {
			if x == prevX {
				rev = append(rev, '+')
			} else {
				rev = append(rev, '-')
			}
		}
		x, y = prevX, prevY
	}
	slices.Reverse(rev)
	return rev
}

// hunks renders lines as unified hunks and returns how many of them are changed
// and the text. Within a run of changed lines the removed lines come first, as
// git writes them. Changes separated by no more than twice diffContext unchanged
// lines share a hunk.
func hunks(lines []diffLine) (int, string) {
	for k := 0; k < len(lines); {
		e := k
		for e < len(lines) && lines[e].op != ' ' {
			e++
		}
		slices.SortStableFunc(lines[k:e], func(x, y diffLine) int { return cmp.Compare(y.op, x.op) })
		k = max(e, k+1)
	}
	var pos []int // the index of each changed line
	for k, l := range lines {
		if l.op != ' ' {
			pos = append(pos, k)
		}
	}
	var out strings.Builder
	// at is how many lines are counted; oldAt and newAt are the old and the new
	// lines among them.
	at, oldAt, newAt := 0, 0, 0
	advance := func(to int) {
		for ; at < to; at++ {
			switch lines[at].op {
			case ' ':
				oldAt++
				newAt++
			case '-':
				oldAt++
			case '+':
				newAt++
			}
		}
	}
	for h := 0; h < len(pos); {
		lo := max(0, pos[h]-diffContext)
		last := pos[h]
		h++
		for h < len(pos) && pos[h]-last-1 <= 2*diffContext {
			last = pos[h]
			h++
		}
		hi := min(len(lines), last+diffContext+1)
		advance(lo)
		oldFrom, newFrom := oldAt, newAt
		advance(hi)
		oldN, newN := oldAt-oldFrom, newAt-newFrom
		// An empty range is named by the line before it, as unified diffs do.
		oldStart, newStart := oldFrom+1, newFrom+1
		if oldN == 0 {
			oldStart = oldFrom
		}
		if newN == 0 {
			newStart = newFrom
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldN, newStart, newN)
		for _, l := range lines[lo:hi] {
			out.WriteByte(l.op)
			out.WriteString(Show(l.text))
			out.WriteByte('\n')
		}
	}
	return len(pos), out.String()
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
// Show is for multi-line text that reaches a person, such as a difference: a
// newline and a tab stay, every other character that could hide text or move
// the cursor is escaped. A path, a name or an add entry is one line, and goes
// through ShowWord instead.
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

// wordEscaper turns the characters that would end a line, or split it, into
// escapes before Show runs.
var wordEscaper = strings.NewReplacer("\r", `\r`, "\n", `\n`, "\t", `\t`)

// ShowWord is Show for one line: a newline, a carriage return and a tab are
// escaped too, as \n, \r and \t, so that the result is one line and a name that
// holds a newline cannot forge a line of a message. Use ShowWord for paths,
// names and entries that reach a person; use Show for multi-line text such as a
// difference.
func ShowWord(s string) string {
	return Show(wordEscaper.Replace(s))
}
