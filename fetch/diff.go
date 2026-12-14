package fetch

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxDiffCells bounds the line table a difference builds: past it, the two
// files are reported whole, not compared line by line.
const maxDiffCells = 4 << 20

// lineDiff is the line difference of old and cur: each line only old has, marked
// "-", and each only cur has, marked "+", in order. It returns how many such
// lines there are, and their text, with control bytes shown as escapes.
func lineDiff(old, cur []byte) (int, string) {
	a := splitLines(old)
	b := splitLines(cur)
	if len(a)*len(b) > maxDiffCells {
		return len(a) + len(b), fmt.Sprintf("-- the files are too long to compare line by line (%d and %d lines); each differs as a whole\n", len(a), len(b))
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
	var out strings.Builder
	changed := 0
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i++
			j++
		case j < len(b) && (i == len(a) || lcs[i*w+j+1] > lcs[(i+1)*w+j]):
			changed++
			out.WriteString("+" + showControl(b[j]) + "\n")
			j++
		default:
			changed++
			out.WriteString("-" + showControl(a[i]) + "\n")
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

// showControl returns s with its control characters shown as escapes rather than
// removed, so that a difference shows what the fetch wrote. A tab stays. Every
// other control character, DEL, the format and line-separator characters (which
// can hide or reorder text on a screen), and each byte of invalid UTF-8 become
// \xNN, or \u{NNNN} above 0xFF.
func showControl(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == '\t' || (c >= 0x20 && c != 0x7f) {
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
