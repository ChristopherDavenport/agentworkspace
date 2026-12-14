package fetch

import (
	"fmt"
	"math/rand"
	"testing"
)

// TestMyersScriptIsAShortestScript tests that the script the search returns
// turns a into b, keeps only lines both have, and is as short as the longest
// common subsequence allows, over many small random pairs of files.
func TestMyersScriptIsAShortestScript(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for trial := range 500 {
		a := randomLines(rng, rng.Intn(12))
		b := randomLines(rng, rng.Intn(12))
		ops, ok := myersScript(a, b, 1000, 1<<20)
		if !ok {
			t.Fatalf("trial %d: the search gave up on %q and %q", trial, a, b)
		}
		i, j, edits := 0, 0, 0
		for _, op := range ops {
			switch op {
			case ' ':
				if i >= len(a) || j >= len(b) || a[i] != b[j] {
					t.Fatalf("trial %d: keeps a line the files do not share: %q, %q, %q", trial, a, b, ops)
				}
				i++
				j++
			case '-':
				i++
				edits++
			case '+':
				j++
				edits++
			default:
				t.Fatalf("trial %d: op %q", trial, op)
			}
		}
		if i != len(a) || j != len(b) {
			t.Fatalf("trial %d: script covers %d of %d and %d of %d lines", trial, i, len(a), j, len(b))
		}
		if want := len(a) + len(b) - 2*lcsLen(a, b); edits != want {
			t.Fatalf("trial %d: %d edits for %q and %q, want the shortest %d", trial, edits, a, b, want)
		}
	}
}

// TestMyersScriptGivesUpPastItsCap tests that a difference longer than the cap
// is not searched for, so that lineDiff can list it whole.
func TestMyersScriptGivesUpPastItsCap(t *testing.T) {
	var a, b []string
	for i := range 50 {
		a = append(a, fmt.Sprint("old ", i))
		b = append(b, fmt.Sprint("new ", i))
	}
	if _, ok := myersScript(a, b, 20, 1<<20); ok {
		t.Error("the search reported a script of 100 edits within a cap of 20")
	}
	if _, ok := myersScript(a, b, 1000, 10); ok {
		t.Error("the search reported a script within a work limit of 10 steps")
	}
}

// randomLines returns n lines over a small alphabet, so that the files share
// many lines.
func randomLines(rng *rand.Rand, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = string(rune('a' + rng.Intn(4)))
	}
	return out
}

// lcsLen is the length of the longest common subsequence of a and b.
func lcsLen(a, b []string) int {
	prev := make([]int, len(b)+1)
	for i := len(a) - 1; i >= 0; i-- {
		cur := make([]int, len(b)+1)
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				cur[j] = prev[j+1] + 1
			} else {
				cur[j] = max(prev[j], cur[j+1])
			}
		}
		prev = cur
	}
	return prev[0]
}
