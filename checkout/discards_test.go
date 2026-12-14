package checkout

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestDiscards is what a place's overlay upper directory holds against the
// directory under it: each layout, the entries listed in order, the total, the
// bytes and the cap. A whiteout needs mknod, so it is in TestDiscardsReportsAWhiteout.
func TestDiscards(t *testing.T) {
	write := func(t *testing.T, p, content string) {
		t.Helper()
		writeFile(t, p, content)
	}
	for _, tc := range []struct {
		name    string
		build   func(t *testing.T, upper, lower string)
		noUpper bool // the upper directory is not made
		max     int  // the cap; 0 means 200
		want    []agentworkspace.Discard
		total   int
		bytes   int64
		wantErr bool
	}{
		{
			name:  "a new file at the top",
			build: func(t *testing.T, upper, lower string) { write(t, filepath.Join(upper, "new.txt"), "x") },
			want:  []agentworkspace.Discard{{Path: "new.txt", Size: 1, Kind: "file"}}, total: 1, bytes: 1,
		},
		{
			name: "a file in an existing directory lists only the file",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(lower, "src", "main.go"), "x")
				write(t, filepath.Join(upper, "src", "new.go"), "yy")
			},
			want: []agentworkspace.Discard{{Path: "src/new.go", Size: 2, Kind: "file"}}, total: 1, bytes: 2,
		},
		{
			name: "a new directory is listed once, with the bytes of its files",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(upper, "build", "a.o"), "abc")
				write(t, filepath.Join(upper, "build", "sub", "b.o"), "de")
			},
			want: []agentworkspace.Discard{{Path: "build", Size: 5, Kind: "dir"}}, total: 1, bytes: 5,
		},
		{
			name: "a directory that is a file in lower is listed as a directory",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(lower, "x"), "x")
				write(t, filepath.Join(upper, "x", "y"), "y")
			},
			want: []agentworkspace.Discard{{Path: "x", Size: 1, Kind: "dir"}}, total: 1, bytes: 1,
		},
		{
			name: "a symbolic link is listed as a link",
			build: func(t *testing.T, upper, lower string) {
				symlink(t, "/etc/passwd", filepath.Join(upper, "link"))
			},
			want: []agentworkspace.Discard{{Path: "link", Kind: "link"}}, total: 1,
		},
		{
			name: "a directory that is a symbolic link in lower is not walked into",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(lower, "real", "f"), "x")
				symlink(t, filepath.Join(lower, "real"), filepath.Join(lower, "link"))
				write(t, filepath.Join(upper, "link", "new.txt"), "yy")
			},
			want: []agentworkspace.Discard{{Path: "link", Size: 2, Kind: "dir"}}, total: 1, bytes: 2,
		},
		{
			name: "entries are listed in lexical order",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(upper, "b.txt"), "x")
				write(t, filepath.Join(upper, "a", "x.txt"), "x")
				write(t, filepath.Join(upper, "c.txt"), "x")
			},
			want: []agentworkspace.Discard{
				{Path: "a", Size: 1, Kind: "dir"},
				{Path: "b.txt", Size: 1, Kind: "file"},
				{Path: "c.txt", Size: 1, Kind: "file"},
			},
			total: 3, bytes: 3,
		},
		{
			name: "the cap keeps the first of the entries and counts them all",
			build: func(t *testing.T, upper, lower string) {
				write(t, filepath.Join(upper, "a"), "x")
				write(t, filepath.Join(upper, "b"), "x")
				write(t, filepath.Join(upper, "c"), "x")
				write(t, filepath.Join(upper, "d", "x"), "xx")
			},
			max:   2,
			want:  []agentworkspace.Discard{{Path: "a", Size: 1, Kind: "file"}, {Path: "b", Size: 1, Kind: "file"}},
			total: 4, bytes: 5,
		},
		{
			name:    "a missing upper directory has nothing to discard",
			noUpper: true,
			want:    nil, total: 0,
		},
		{
			name: "an upper that is a file cannot be listed",
			build: func(t *testing.T, upper, lower string) {
				if err := os.Remove(upper); err != nil {
					t.Fatal(err)
				}
				write(t, upper, "x")
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			upper, lower := filepath.Join(root, "upper"), filepath.Join(root, "lower")
			mkdir(t, upper)
			mkdir(t, lower)
			if tc.noUpper {
				if err := os.RemoveAll(upper); err != nil {
					t.Fatal(err)
				}
			}
			if tc.build != nil {
				tc.build(t, upper, lower)
			}
			max := tc.max
			if max == 0 {
				max = 200
			}
			got, err := Discards(upper, lower, max)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Discards error = %v, want an error %t", err, tc.wantErr)
			}
			if !slices.Equal(got.Items, tc.want) || got.Total != tc.total || got.Bytes != tc.bytes {
				t.Errorf("Discards = %+v; want items %+v, total %d, bytes %d", got, tc.want, tc.total, tc.bytes)
			}
		})
	}
}

// TestDiscardsDoesNotFollowALinkOut is a link in the upper directory that points
// at a directory outside it, with files in that directory. The link is listed
// as a link, and nothing behind it is.
func TestDiscardsDoesNotFollowALinkOut(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	writeFile(t, filepath.Join(outside, "secret", "a.txt"), "secret")
	writeFile(t, filepath.Join(outside, "b.txt"), "secret")
	upper, lower := filepath.Join(root, "upper"), filepath.Join(root, "lower")
	mkdir(t, upper)
	mkdir(t, lower)
	symlink(t, outside, filepath.Join(upper, "link"))

	got, err := Discards(upper, lower, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []agentworkspace.Discard{{Path: "link", Kind: "link"}}
	if !slices.Equal(got.Items, want) || got.Total != 1 || got.Bytes != 0 {
		t.Errorf("Discards = %+v, want the link alone: %+v", got, want)
	}
}

// TestDiscardsReportsAWhiteout is a whiteout, the character device overlay makes
// for a file it deletes. It needs mknod, which needs privilege, so the test is
// skipped where mknod refuses.
func TestDiscardsReportsAWhiteout(t *testing.T) {
	root := t.TempDir()
	upper, lower := filepath.Join(root, "upper"), filepath.Join(root, "lower")
	mkdir(t, upper)
	mkdir(t, lower)
	whiteout := filepath.Join(upper, "gone")
	if out, err := exec.Command("mknod", whiteout, "c", "0", "0").CombinedOutput(); err != nil {
		t.Skipf("mknod refuses a whiteout here: %v: %s", err, out)
	}
	got, err := Discards(upper, lower, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []agentworkspace.Discard{{Path: "gone", Kind: "deleted"}}
	if !slices.Equal(got.Items, want) || got.Total != 1 {
		t.Errorf("Discards = %+v, want the whiteout as deleted: %+v", got, want)
	}
}

// TestIsWhiteout is what isWhiteout shows without privilege: a regular file and a
// directory are not whiteouts.
func TestIsWhiteout(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	writeFile(t, file, "x")
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "a regular file", path: file},
		{name: "a directory", path: dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fi, err := os.Lstat(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if isWhiteout(fi) {
				t.Errorf("isWhiteout(%s) = true, want false", tc.name)
			}
		})
	}
}
