package checkout

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// sampleManifest is a manifest with every kind of field set, so a round trip
// shows each one survives.
func sampleManifest() Manifest {
	return Manifest{
		ID:            "place-1",
		Location:      "/home/me/work",
		Made:          true,
		ContainerName: "place-1-box",
		ContainerID:   "abc123",
		ImageID:       "sha256:fed",
		Runtime:       agentworkspace.RuntimeRunc,
		User:          "1000:1000",
		Limits:        agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 1 << 30, PIDs: 512},
		Mounts: []Mount{
			{Source: "/home/me/work/app", Target: "/work/app", Kind: "bind"},
			{Source: "/home/me/work/app/.git/objects", Target: "/checkout/objects/0", ReadOnly: true, Kind: "bind"},
		},
		Repos: []ManifestRepo{{
			Path:        "/home/me/work/app",
			Clone:       "/state/place-1/clones/app",
			Objects:     []string{"/home/me/work/app/.git/objects"},
			StartBranch: "refs/heads/main",
			StartHead:   "abc",
			StartRefs:   map[string]string{"refs/heads/main": "abc"},
			StartTree:   "fed",
			Stash:       "def",
			Pins:        []string{"refs/workspace-pin/place-1/app/start", "refs/workspace-pin/place-1/app/stash"},
			From:        "feature",
			Gitlinks:    map[string]string{"vendor/dep": "0123456789abcdef0123456789abcdef01234567"},
			Committed:   "failed: git could not commit /home/me/work/app",
			Bundle:      "/state/place-1/bundles/app.bundle",
			Err:         "checkout: unbundle: early EOF",
			Retryable:   true,
		}, {
			Path:      "/home/me/work/lib",
			Clone:     "/state/place-1/clones/lib",
			StartHead: "def",
			Committed: "clean",
			Landed:    true,
		}},
		Ignored:      []string{"build"},
		SleepPID:     4242,
		OutsideUpper: "/state/place-1/upper",
		Volumes:      []string{"place-1-upper", "place-1-ignored"},
		Version:      1,
	}
}

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := sampleManifest()
	if err := WriteManifest(dir, want); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("manifest mode = %v, want 0600", fi.Mode().Perm())
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadManifest = %+v, want %+v", got, want)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"sleep_pid": 4242`, `"outside_upper": "/state/place-1/upper"`, `"volumes": [`, `"gitlinks": {`, `"committed": "failed: git could not commit /home/me/work/app"`, `"landed": true`, `"retryable": true`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("the manifest lacks %s", key)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the directory holds %d entries after a write, want the manifest alone", len(entries))
	}
	if _, err := ReadManifest(filepath.Join(dir, "missing")); err == nil {
		t.Error("ReadManifest of a missing directory succeeded")
	}
}

func TestUpdateManifestChangesWhatItReads(t *testing.T) {
	dir := t.TempDir()
	m := sampleManifest()
	m.Made = false
	if err := WriteManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	if err := UpdateManifest(dir, func(m *Manifest) {
		m.Made = true
		m.ContainerID = "new"
	}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Made || got.ContainerID != "new" || got.ID != m.ID {
		t.Errorf("after UpdateManifest: Made %v, ContainerID %q, ID %q", got.Made, got.ContainerID, got.ID)
	}
}

// TestAManifestLeftoverTempFileIsIgnored checks crash safety: a temporary file
// a write left behind when it was cut off does not stand for the manifest, so
// ReadManifest reads the last complete one.
func TestAManifestLeftoverTempFileIsIgnored(t *testing.T) {
	dir := t.TempDir()
	want := sampleManifest()
	if err := WriteManifest(dir, want); err != nil {
		t.Fatal(err)
	}
	// A write cut off after the temporary file was created, with half its
	// content, and a newer one that was never renamed.
	writeFile(t, filepath.Join(dir, "manifest-123456.tmp"), `{"id": "half`)
	writeFile(t, filepath.Join(dir, "manifest-654321.tmp"), `{"id": "newer", "version": 1}`)
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ReadManifest = %+v, want the last complete manifest %+v", got, want)
	}
}

func TestAManifestOfAnotherVersionIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{name: "a newer version", body: `{"id": "x", "version": 2}`},
		{name: "a missing version", body: `{"id": "x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "manifest.json"), tc.body)
			_, err := ReadManifest(dir)
			if err == nil || !strings.Contains(err.Error(), "checkout:") || !strings.Contains(err.Error(), "version") {
				t.Fatalf("ReadManifest = %v; want a refusal naming the version", err)
			}
		})
	}
}
