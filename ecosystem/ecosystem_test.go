package ecosystem_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// lang is a hand-made Ecosystem that holds just what these tests give it.
type lang struct {
	name       string
	caches     []ecosystem.Cache
	offline    map[string]string
	afterFetch [][]string
}

func (l lang) Name() string                   { return l.name }
func (l lang) Recognise(*os.Root) bool        { return false }
func (l lang) Toolchain() ecosystem.Toolchain { return ecosystem.Toolchain{} }
func (l lang) Caches() []ecosystem.Cache      { return slices.Clone(l.caches) }
func (l lang) Offline() map[string]string     { return l.offline }
func (l lang) AfterFetch() [][]string         { return l.afterFetch }
func (l lang) Context() []string              { return nil }
func (l lang) Dirs() ecosystem.Dirs           { return ecosystem.Dirs{} }
func (l lang) Dependencies(string, []string) (fetch.Request, error) {
	return fetch.Request{}, errors.New("lang does not fetch")
}

// rootWith is a project directory under t.TempDir() holding files, each relative
// path mapped to its content, opened as the *os.Root the project is read through.
func rootWith(t *testing.T, files map[string]string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

// TestExpandHome holds the placeholder to its rule: a leading {home} is replaced
// by the home, alone or followed by /, and anywhere else it is an error, as is an
// empty or relative home.
func TestExpandHome(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		home    string
		want    string
		wantErr bool
	}{
		{"no placeholder", "/var/cache/x", "/home/dax", "/var/cache/x", false},
		{"empty value", "", "/home/dax", "", false},
		{"home alone", "{home}", "/home/dax", "/home/dax", false},
		{"home then a path", "{home}/.cargo", "/home/dax", "/home/dax/.cargo", false},
		{"home with a trailing slash", "{home}/.cargo", "/home/dax/", "/home/dax/.cargo", false},
		{"root as the home", "{home}/.cargo", "/", "/.cargo", false},
		{"root as the home, alone", "{home}", "/", "/", false},
		{"empty home, no placeholder", "/var/cache/x", "", "", true},
		{"empty home", "{home}/.cargo", "", "", true},
		{"relative home", "{home}/.cargo", "dax", "", true},
		{"placeholder not leading", "/x/{home}", "/home/dax", "", true},
		{"placeholder in the middle", "a{home}/x", "/home/dax", "", true},
		{"placeholder followed by a letter", "{home}x", "/home/dax", "", true},
		{"placeholder twice", "{home}/{home}", "/home/dax", "", true},
		{"placeholder with a relative value", "{home}x/y", "/home/dax", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ecosystem.ExpandHome(tt.value, tt.home)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExpandHome(%q, %q) error = %v, want error %v", tt.value, tt.home, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ExpandHome(%q, %q) = %q, want %q", tt.value, tt.home, got, tt.want)
			}
		})
	}
}

// TestCacheDirRefusesWholeHomes holds a literal cache directory to the rule that a
// place never mounts a credential or a whole home directory: the root, /home,
// /root, /Users, one element under /home or /Users, and the credential names. A
// directory under such a home, one element deeper, is not refused for that.
func TestCacheDirRefusesWholeHomes(t *testing.T) {
	tests := []struct {
		dir     string
		refused bool
	}{
		{"/", true},
		{"/home", true},
		{"/root", true},
		{"/Users", true},
		{"/home/chris", true},
		{"/Users/chris", true},
		{"/home/chris/", true},
		{"/home/chris/.ssh", true},
		{"/home/chris/.cargo", true},
		{"/home/chris/.cargo/credentials.toml", true},
		{"/home/chris/cache", false},
		{"/Users/chris/cache", false},
		{"/root/cache", false},
		{"/var/cache/tool", false},
		{"/srv", false},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			_, err := ecosystem.ResolveCacheDir(context.Background(), cacheWith(ecosystem.CacheDir{Path: tt.dir}), ecosystem.ResolveOptions{})
			// An accepted directory may still fail to resolve on this machine
			// (/root is often unreadable), so only the refusal is held.
			if got := errors.Is(err, ecosystem.ErrCacheRefused); got != tt.refused {
				t.Fatalf("ResolveCacheDir(%q): error = %v, want refused %v", tt.dir, err, tt.refused)
			}
		})
	}
}

func TestPinWant(t *testing.T) {
	root := rootWith(t, map[string]string{"go.mod": "module x\n\ngo 1.26\n\ntoolchain go1.26.12\n"})
	tests := []struct {
		name    string
		pin     ecosystem.Pin
		want    string
		wantOK  bool
		wantErr bool
	}{
		{"the toolchain line", ecosystem.Pin{File: "go.mod", Match: `(?m)^toolchain\s+go(\S+)`}, "1.26.12", true, false},
		{"no match", ecosystem.Pin{File: "go.mod", Match: `(?m)^rust\s+(\S+)`}, "", false, false},
		{"file absent", ecosystem.Pin{File: ".nvmrc", Match: `(\S+)`}, "", false, false},
		{"match does not compile", ecosystem.Pin{File: "go.mod", Match: `(`}, "", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := tt.pin.Want(root)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %v", err, tt.wantErr)
			}
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("Want = %q, %v; want %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestAccessNamesInConfig(t *testing.T) {
	for _, tt := range []struct {
		a    ecosystem.Access
		name string
	}{{ecosystem.Shared, "shared"}, {ecosystem.PerPlace, "place"}} {
		b, err := json.Marshal(tt.a)
		if err != nil || string(b) != `"`+tt.name+`"` {
			t.Errorf("Marshal(%v) = %s, %v; want %q", tt.a, b, err, tt.name)
		}
		var back ecosystem.Access
		if err := json.Unmarshal(b, &back); err != nil || back != tt.a {
			t.Errorf("Unmarshal(%s) = %v, %v; want %v", b, back, err, tt.a)
		}
	}
	var a ecosystem.Access
	if err := json.Unmarshal([]byte(`"temp"`), &a); err == nil {
		t.Errorf("an access that is not shared or place was read as %v", a)
	}
	if b, err := json.Marshal(ecosystem.Access(9)); err == nil {
		t.Errorf("an unknown access was written as %s", b)
	}
}

// TestCacheInConfig holds a cache's JSON form: its field names, a dir that is a
// string for a path and an array for a command, and no other dir.
func TestCacheInConfig(t *testing.T) {
	for _, tt := range []struct {
		json string
		want ecosystem.Cache
	}{
		{`{"name":"c","env":"H","access":"shared","dir":"/c","under":"u","overlay":true,"replace":["x/**"],"read_root":true}`,
			ecosystem.Cache{Name: "c", Env: "H", Access: ecosystem.Shared, Dir: ecosystem.CacheDir{Path: "/c"}, Under: "u", Overlay: true, Replace: []string{"x/**"}, ReadRoot: true}},
		{`{"name":"c","access":"place","dir":["tool","dir"]}`,
			ecosystem.Cache{Name: "c", Access: ecosystem.PerPlace, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}}}},
		{`{"name":"c","access":"place","dir":["tool","dir"],"dir_env":{"TOOL_OFFLINE":"1"},"dir_pass":["TOOL_ROOT"]}`,
			ecosystem.Cache{Name: "c", Access: ecosystem.PerPlace, Dir: ecosystem.CacheDir{Command: []string{"tool", "dir"}},
				DirEnv: map[string]string{"TOOL_OFFLINE": "1"}, DirPass: []string{"TOOL_ROOT"}}},
	} {
		var got ecosystem.Cache
		if err := json.Unmarshal([]byte(tt.json), &got); err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Unmarshal(%s) = %+v, %v; want %+v", tt.json, got, err, tt.want)
		}
		b, err := json.Marshal(tt.want)
		if err != nil {
			t.Fatal(err)
		}
		var back ecosystem.Cache
		if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, tt.want) {
			t.Errorf("round trip of %+v through %s = %+v, %v", tt.want, b, back, err)
		}
	}
	var c ecosystem.Cache
	if err := json.Unmarshal([]byte(`{"name":"c","access":"shared","dir":3}`), &c); err == nil {
		t.Errorf("a dir that is neither a string nor an array was read as %+v", c.Dir)
	}
}
