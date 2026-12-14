package container

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckSource runs CheckSource over the host paths a caller might mount by
// other means. The home directory and the default lock directory are made
// under a test directory of their own, and the lock directory is held in
// another. Each path is also given to checkBinds as a writable bind, so the
// shared rules cannot drift apart: the two agree on every path here.
func TestCheckSource(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tmp, "home")
	cache := filepath.Join(tmp, "cache")
	holder := filepath.Join(tmp, "holder")
	lock := filepath.Join(holder, "locks")
	defLock := filepath.Join(cache, "agentworkspace", "containers")
	project := filepath.Join(tmp, "project")
	for _, dir := range []string{home, lock, filepath.Join(lock, "sub"), defLock, project} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(tmp, "link")
	if err := os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", cache)

	tests := []struct {
		name    string
		path    string
		wantErr bool
		// want is a part of the refusal's text, when there is a refusal.
		want string
	}{
		{name: "the home directory", path: home, wantErr: true, want: "home directory"},
		{name: "an ancestor of home", path: tmp, wantErr: true, want: "home directory"},
		{name: "a path under /run that does not exist", path: "/run/x", wantErr: true},
		{name: "/proc", path: "/proc", wantErr: true, want: "system directory: /proc"},
		{name: "the lock directory", path: lock, wantErr: true, want: "lock directory"},
		{name: "a directory under the lock directory", path: filepath.Join(lock, "sub"), wantErr: true, want: "lock directory"},
		{name: "a directory holding the lock directory", path: holder, wantErr: true, want: "lock directory"},
		{name: "the default lock directory", path: defLock, wantErr: true, want: "lock directory"},
		{name: "a symlink to an ordinary directory", path: link, wantErr: true, want: "goes through a link"},
		{name: "an ordinary directory", path: project, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckSource(context.Background(), tt.path, lock)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("CheckSource(%q) = %v, want nil", tt.path, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("CheckSource(%q) = %v, want an error naming %q", tt.path, err, tt.want)
			}
			bind := Config{Mounts: []Mount{{Source: tt.path, Target: "/work"}}}
			if berr := checkBinds(bind, lock); (berr != nil) != (err != nil) {
				t.Fatalf("checkBinds of %q = %v, but CheckSource = %v; the two must agree", tt.path, berr, err)
			}
		})
	}
}
