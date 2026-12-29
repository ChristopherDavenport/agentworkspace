package checkout

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// fakeImageID is the content id the fake docker gives the test image.
var fakeImageID = "sha256:" + strings.Repeat("a", 64)

// TestMakeReadsTheImagePATHByItsContentID: Make reads the image's environment by the image's content id, not by the reference the request
// names, so a tag moved meanwhile does not change what the place is told.
func TestMakeReadsTheImagePATHByItsContentID(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "go")
	makeWithEcosystem(t, f, "go")

	envs := f.docker.find("{{json .Config.Env}}")
	if len(envs) != 1 {
		t.Fatalf("the image environment was read %d times, want once", len(envs))
	}
	if !strings.Contains(envs[0], fakeImageID) || strings.Contains(envs[0], "example/dev:1") {
		t.Errorf("the image environment was read by %q, want the content id %s and not the reference", envs[0], fakeImageID)
	}
}

// TestExecArgvHasTheImagePATHWithoutEcosystems: a command in a place with no
// ecosystem runs with the image's PATH, so the image's tools are found in a
// repository that no ecosystem is detected in.
func TestExecArgvHasTheImagePATHWithoutEcosystems(t *testing.T) {
	const imagePath = "/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin"
	f := newDockerFixture(t)
	f.docker.rules = append([]fakeRule{{has: "{{json .Config.Env}}", out: `["PATH=` + imagePath + `"]` + "\n"}}, f.docker.rules...)
	id, _ := makeExecPlace(t, f, "")
	argv, err := f.m.ExecArgv(context.Background(), id, ExecRequest{Argv: []string{"go", "version"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(argv, "PATH="+imagePath) {
		t.Errorf("ExecArgv = %q, want the image's PATH %s", argv, imagePath)
	}
}

// TestMakeIgnoresTheImagesOtherEnvironmentEntries: an image whose environment holds
// an entry that is not NAME=value is not refused; Make takes the PATH and ignores
// the rest.
func TestMakeIgnoresTheImagesOtherEnvironmentEntries(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "go")
	f.docker.rules = append([]fakeRule{{
		has: "{{json .Config.Env}}",
		out: `["NOT A NAME","RUSTUP_HOME=/usr/local/rustup","PATH=/usr/local/cargo/bin:/usr/bin"]` + "\n",
	}}, f.docker.rules...)
	id := makeWithEcosystem(t, f, "go")

	mf, err := ReadManifest(filepath.Join(f.state, id))
	if err != nil {
		t.Fatal(err)
	}
	if mf.ImagePath != "/usr/local/cargo/bin:/usr/bin" {
		t.Errorf("manifest ImagePath = %q, want the image's PATH", mf.ImagePath)
	}
}

// TestAfterFetchKeepsThePATHDockerOptionsSet: when DockerOptions.Env sets PATH, the
// after-fetch step runs with that PATH, which the place's container runs with, and
// not with the image's.
func TestAfterFetchKeepsThePATHDockerOptionsSet(t *testing.T) {
	var calls int
	f := fetchFixture(t, noFetch(&calls), "npm")
	f.docker.rules = append([]fakeRule{{has: "{{json .Config.Env}}", out: `["PATH=/usr/local/cargo/bin"]` + "\n"}}, f.docker.rules...)
	o := f.m.o
	const envPATH = "PATH=/opt/tools/bin:/usr/bin"
	o.Env = []string{envPATH}
	m, err := NewDocker(o)
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	id := makeWithEcosystem(t, f, "npm")

	// The place is made with the environment's PATH: its container's run carries it.
	requireCalls(t, f.docker, envPATH, true)

	res, err := f.m.Fetch(context.Background(), id, agentworkspace.FetchRequest{Ecosystem: "npm", Dir: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Failed != "" {
		t.Fatalf("the fetch did not run: %+v", res)
	}
	steps := requireCalls(t, f.docker, "npm install --offline", true)
	if strings.Contains(steps[0], "PATH=/usr/local/cargo/bin") || strings.Contains(steps[0], "PATH="+fixedPATH) {
		t.Errorf("the step ran with a PATH of its own: %s; want the one DockerOptions.Env sets", steps[0])
	}
}
