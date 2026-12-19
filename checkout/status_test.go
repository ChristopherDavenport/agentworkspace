package checkout

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test when fn does not return in time, which is how a read that
// blocks on a FIFO shows.
func within(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("the call did not return: it blocked")
	}
}

func TestReadExitsOfAStatusFileAContainerMayHaveWritten(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "0\n1\n")
	tests := []struct {
		name  string
		plant func(dir string)
		want  []int
		ok    bool
	}{
		{"the script's file", func(d string) { writeFile(t, filepath.Join(d, "exit"), "0\n3\n") }, []int{0, 3}, true},
		{"no file", func(string) {}, nil, true},
		{"an empty file", func(d string) { writeFile(t, filepath.Join(d, "exit"), "") }, nil, true},
		{"a FIFO", func(d string) {
			if err := syscall.Mkfifo(filepath.Join(d, "exit"), 0o600); err != nil {
				t.Skipf("no FIFOs: %v", err)
			}
		}, nil, false},
		{"a link to a host file", func(d string) { symlink(t, filepath.Join(outside, "secret"), filepath.Join(d, "exit")) }, nil, false},
		{"a directory", func(d string) { mkdir(t, filepath.Join(d, "exit")) }, nil, false},
		{"too large", func(d string) { writeFile(t, filepath.Join(d, "exit"), strings.Repeat("0\n", maxStatusFile)) }, nil, false},
		{"not integers", func(d string) { writeFile(t, filepath.Join(d, "exit"), "0\nsecret words\n") }, nil, false},
		{"a blank line", func(d string) { writeFile(t, filepath.Join(d, "exit"), "0\n\n1\n") }, nil, false},
		{"out of range", func(d string) { writeFile(t, filepath.Join(d, "exit"), "999\n") }, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.plant(dir)
			var got []int
			var ok bool
			within(t, 10*time.Second, func() { got, ok = readExits(dir, "exit") })
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Errorf("readExits = %v, %t; want %v, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(outside, "secret")); err != nil {
		t.Fatal(err)
	}
}
