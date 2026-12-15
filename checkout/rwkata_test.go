package checkout

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// TestKataFileOverFile is the table of what kata would empty: a file mounted over
// a file, or over a missing path, inside a writable bind of a host directory.
// Each case gives the mounts in order and whether kata is the runtime; the
// refused case names the target.
func TestKataFileOverFile(t *testing.T) {
	root := t.TempDir()
	rw := filepath.Join(root, "rw")
	ro := filepath.Join(root, "ro")
	mkdir(t, rw)
	mkdir(t, ro)
	src := filepath.Join(root, "src.txt")
	writeFile(t, src, "from the host\n")
	srcDir := filepath.Join(root, "srcdir")
	mkdir(t, srcDir)
	inRW := filepath.Join(rw, "f.txt")
	writeFile(t, inRW, "the person's\n")
	inRO := filepath.Join(ro, "f.txt")
	writeFile(t, inRO, "the person's\n")
	sub := filepath.Join(rw, "sub")
	mkdir(t, sub)
	missing := filepath.Join(rw, "missing.txt")
	outside := filepath.Join(root, "outside.txt")
	writeFile(t, outside, "outside\n")

	rwBind := container.Mount{Source: rw, Target: rw}
	fileOverFile := []container.Mount{rwBind, {Source: src, Target: inRW, ReadOnly: true}}
	cases := []struct {
		name   string
		mounts []container.Mount
		kata   bool
		want   string
	}{
		{"kata: a file over a file in a writable directory is refused", fileOverFile, true, inRW},
		{"kata: a file over a file, read-write, is refused too", []container.Mount{rwBind, {Source: src, Target: inRW}}, true, inRW},
		{"runsc: a file over a file in a writable directory is kept", fileOverFile, false, ""},
		{"kata: a directory over a directory is kept", []container.Mount{rwBind, {Source: srcDir, Target: sub}}, true, ""},
		{"kata: a file under a read-only parent is kept", []container.Mount{{Source: ro, Target: ro, ReadOnly: true}, {Source: src, Target: inRO, ReadOnly: true}}, true, ""},
		{"kata: a file over a missing path in a writable directory is refused", []container.Mount{rwBind, {Source: src, Target: missing}}, true, missing},
		{"kata: a file outside every writable directory is kept", []container.Mount{rwBind, {Source: src, Target: outside}}, true, ""},
		{"kata: a file in a writable volume is kept", []container.Mount{{Source: "vol", Target: rw, Volume: true}, {Source: src, Target: inRW}}, true, ""},
		{"kata: a file over a directory is not a file over a file", []container.Mount{rwBind, {Source: src, Target: sub}}, true, ""},
		{"kata: a directory over a file target is not a file over a file", []container.Mount{rwBind, {Source: srcDir, Target: inRW}}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, bad := kataFileOverFile(c.mounts, c.kata)
			if bad != (c.want != "") || got != c.want {
				t.Errorf("kataFileOverFile = %q, %v; want %q", got, bad, c.want)
			}
		})
	}
}

// TestIsKataRuntimeByFamily is the table of runtime names the kata rules apply
// to: any name whose RuntimeFamily is kata, and no other.
func TestIsKataRuntimeByFamily(t *testing.T) {
	for name, want := range map[string]bool{
		"kata":                  true,
		"kata-qemu":             true,
		"kata-fc":               true,
		"io.containerd.kata.v2": true,
		"runsc":                 false,
		"runsc-kvm":             false,
		"io.containerd.runc.v2": false,
		"docker":                false,
		"":                      false,
	} {
		if got := isKataRuntime(agentworkspace.Runtime(name)); got != want {
			t.Errorf("isKataRuntime(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestMakeInRWModeRefusesAFileOverAFileOnKataByDockerName is the refusal of
// TestMakeInRWModeRefusesAFileOverAFileOnKata for a runtime named as docker names
// it: the family decides, so io.containerd.kata.v2 is kata.
func TestMakeInRWModeRefusesAFileOverAFileOnKataByDockerName(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	req.Runtime = agentworkspace.Runtime("io.containerd.kata.v2")
	if _, err := m.Make(context.Background(), req); err == nil || !strings.Contains(err.Error(), "rw mode on kata would empty") {
		t.Fatalf("Make on io.containerd.kata.v2 = %v, want the kata refusal", err)
	}
	if entries, err := stateEntries(filepath.Join(root, "state")); err != nil || len(entries) != 0 {
		t.Errorf("the state directory holds %v (%v), want nothing", entries, err)
	}
	requireCalls(t, d, "run -d --init", false)
}

// TestMakeInRWModeRefusesAFileOverAFileOnKata makes the rw fixture, which has a
// linked worktree whose .git file the place mounts over, on kata. Make is refused
// before anything is started or written: the state directory stays empty, no
// container runs, and the person's wt/.git is as it was.
func TestMakeInRWModeRefusesAFileOverAFileOnKata(t *testing.T) {
	g := testGit(t)
	root := t.TempDir()
	app, _ := rwFixtureRepo(t, g, root)
	gitFile := filepath.Join(app, "wt", ".git")
	before, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	d := newFakeDocker()
	m := makerIn(t, g, root, d)
	req := makeRequest(app)
	req.Mode = agentworkspace.ModeRW
	req.Runtime = agentworkspace.RuntimeKata
	_, err = m.Make(context.Background(), req)
	if err == nil {
		t.Fatal("Make on kata with a generated .git file over the person's succeeded")
	}
	// The fixture's submodule has a .git file too; either may be named first.
	named := strings.Contains(err.Error(), "rw mode on kata would empty \""+gitFile+"\"") ||
		strings.Contains(err.Error(), "rw mode on kata would empty \""+filepath.Join(app, "libs", "sub", ".git")+"\"")
	if !named {
		t.Errorf("Make = %v, want the kata refusal naming a .git file", err)
	}
	if entries, err := stateEntries(filepath.Join(root, "state")); err != nil || len(entries) != 0 {
		t.Errorf("the state directory holds %v (%v), want nothing", entries, err)
	}
	requireCalls(t, d, "run -d --init", false)
	if got, err := os.ReadFile(gitFile); err != nil || string(got) != string(before) {
		t.Errorf("the person's wt/.git = %q, %v; want it unchanged", got, err)
	}
}
