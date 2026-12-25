package checkout

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckOverlayHost(t *testing.T) {
	for _, tc := range []struct {
		name, info, want string
	}{
		{"root docker", `{"SecurityOptions":["name=apparmor"],"OperatingSystem":"Ubuntu 24.04"}`, ""},
		{"rootless", `{"SecurityOptions":["name=rootless"],"OperatingSystem":"Ubuntu"}`, "rootless"},
		{"docker desktop", `{"SecurityOptions":[],"OperatingSystem":"Docker Desktop"}`, "Docker Desktop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{rules: []fakeRule{{has: "info --format", out: tc.info}}}
			err := CheckOverlayHost(context.Background(), f)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("CheckOverlayHost: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("CheckOverlayHost: %v, want an error naming %q", err, tc.want)
			}
		})
	}
}

func TestCheckOverlayPath(t *testing.T) {
	for _, p := range []string{"relative", "/a:b", "/a,b", `/a\b`} {
		if err := CheckOverlayPath(p); err == nil {
			t.Errorf("CheckOverlayPath(%q) = nil, want a refusal", p)
		}
	}
	if err := CheckOverlayPath("/srv/project"); err != nil {
		t.Errorf("CheckOverlayPath of a plain absolute path: %v", err)
	}
}

func TestMakeOverlayCommand(t *testing.T) {
	ctx := context.Background()
	lower := filepath.Join(t.TempDir(), "lower")
	mkdir(t, lower)
	lockDir := t.TempDir()
	dir := filepath.Join(t.TempDir(), "overlays")
	f := newFakeDocker()
	const id = "abc123def456"
	const name = "agentworkspace-checkout-" + id

	ov, err := MakeOverlay(ctx, f, lockDir, id, name, lower, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := name + "-ov-0"; ov.Volume != want {
		t.Errorf("volume = %q, want %q", ov.Volume, want)
	}
	if want := filepath.Join(dir, "0", "upper"); ov.Upper != want {
		t.Errorf("upper = %q, want %q", ov.Upper, want)
	}
	calls := requireCalls(t, f, "volume create", true)
	call := calls[0]
	for _, want := range []string{
		"volume create --driver local --opt type=overlay --opt device=overlay",
		"--opt o=lowerdir=" + lower + ",upperdir=" + ov.Upper + ",workdir=" + ov.Work,
		"--label agentworkspace.checkout=" + id,
		"--label agentworkspace.checkout=" + id + " " + ov.Volume,
	} {
		if !strings.Contains(call, want) {
			t.Errorf("volume create = %q, want it to contain %q", call, want)
		}
	}
	if _, err := os.Stat(ov.Work); err != nil {
		t.Errorf("work directory not made: %v", err)
	}
}

func TestMakeOverlayRefusesALowerUnderTheLockDir(t *testing.T) {
	lockDir := t.TempDir()
	lower := filepath.Join(lockDir, "proxy")
	mkdir(t, lower)
	f := newFakeDocker()
	_, err := MakeOverlay(context.Background(), f, lockDir, "abc123def456", "agentworkspace-checkout-abc123def456", lower, filepath.Join(t.TempDir(), "o"), 0)
	if err == nil {
		t.Fatal("MakeOverlay over a lower under the lock directory succeeded")
	}
	requireCalls(t, f, "volume create", false)
}

func TestRemoveOverlaysRemovesOnlyThePlacesVolumes(t *testing.T) {
	f := newFakeDocker()
	const id = "aaa"
	f.volumes = []string{
		"agentworkspace-checkout-aaa-ov-0",
		"agentworkspace-checkout-aaa-ov-1",
		"agentworkspace-checkout-aaab-ov-0", // another place, whose name starts with this one's
	}
	if err := RemoveOverlays(context.Background(), f, id, "agentworkspace-checkout-aaa", "img", ""); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, f, "volume rm -f agentworkspace-checkout-aaa-ov-0", true)
	requireCalls(t, f, "volume rm -f agentworkspace-checkout-aaa-ov-1", true)
	requireCalls(t, f, "volume rm -f agentworkspace-checkout-aaab-ov-0", false)
	if want := []string{"agentworkspace-checkout-aaab-ov-0"}; !slices.Equal(f.volumesLeft(), want) {
		t.Errorf("volumes left = %v, want %v", f.volumesLeft(), want)
	}
	requireCalls(t, f, "run --rm", false)
}

func TestRemoveOverlaysWipesAndRemovesItsDirectory(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "overlays")
	mkdir(t, filepath.Join(dir, "0", "upper"))
	writeFile(t, filepath.Join(dir, "0", "upper", "f"), "x")
	f := newFakeDocker()
	if err := RemoveOverlays(ctx, f, "aaa", "agentworkspace-checkout-aaa", "img", dir); err != nil {
		t.Fatal(err)
	}
	requireCalls(t, f, "run --rm --user 0:0 --network none --entrypoint sh --read-only --security-opt no-new-privileges --cap-drop ALL --cap-add DAC_OVERRIDE --cap-add FOWNER -v "+dir+":/s img -c rm -rf /s/* /s/.[!.]* /s/..?*", true)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("overlay directory still there: %v", err)
	}
}

func TestRemoveOverlaysKeepsADirectoryWhoseWipeFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "overlays")
	mkdir(t, dir)
	f := &fakeDocker{rules: []fakeRule{{has: "run --rm", exit: 1}}}
	if err := RemoveOverlays(context.Background(), f, "aaa", "agentworkspace-checkout-aaa", "img", dir); err == nil {
		t.Fatal("RemoveOverlays with a failed wipe returned nil")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("directory of a failed wipe removed: %v", err)
	}
}
