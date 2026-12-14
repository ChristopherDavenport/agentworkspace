package checkout

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// fetchFixture is a dockerFixture over the repositories a and b, whose maker
// holds the shipped ecosystems named, and whose fetch runs through runner (nil
// takes the default). The fake docker answers the place's commands.
func fetchFixture(t *testing.T, runner fetch.Runner, names ...string) *dockerFixture {
	t.Helper()
	f := newDockerFixture(t)
	shipped, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	var ecos []ecosystem.Ecosystem
	for _, n := range names {
		cfg, ok := shipped[n]
		if !ok {
			t.Fatalf("no shipped ecosystem %q", n)
		}
		e, err := ecosystem.FromConfig(n, cfg)
		if err != nil {
			t.Fatal(err)
		}
		ecos = append(ecos, e)
	}
	m, err := NewDocker(DockerOptions{
		StateDir:    f.state,
		LockDir:     filepath.Join(filepath.Dir(f.state), "lock"),
		User:        currentUser(),
		Docker:      f.docker,
		Git:         f.g,
		Ecosystems:  ecos,
		FetchRunner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.m = m
	return f
}

// TestMakeRecordsTheEcosystemsAndTheirHosts makes a place that names the go
// ecosystem: the place's manifest records the name, and Made gives the hosts
// the go fetch may reach, from the config. A name the config does not hold is
// refused before anything is made.
func TestMakeRecordsTheEcosystemsAndTheirHosts(t *testing.T) {
	f := fetchFixture(t, nil, "go")
	ctx := context.Background()
	req := makeRequest(f.ws)
	req.Ecosystems = []string{"go"}
	made, err := f.m.Make(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := made.FetchHosts["go"], []string{"proxy.golang.org", "sum.golang.org"}; !slices.Equal(got, want) || len(made.FetchHosts) != 1 {
		t.Errorf("FetchHosts = %v, want go: %v", made.FetchHosts, want)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mf.Ecosystems, []string{"go"}) {
		t.Errorf("manifest Ecosystems = %v, want [go]", mf.Ecosystems)
	}
}

// TestMakeRefusesAnEcosystemTheConfigLacks checks that Make refuses a name the
// maker's config does not hold, making nothing, and that NewDocker refuses a
// config that lists one ecosystem twice.
func TestMakeRefusesAnEcosystemTheConfigLacks(t *testing.T) {
	f := fetchFixture(t, nil, "go")
	req := makeRequest(f.ws)
	req.Ecosystems = []string{"npm"}
	if _, err := f.m.Make(context.Background(), req); err == nil {
		t.Fatal("Make of an ecosystem the config lacks did not fail")
	}
	requireCalls(t, f.docker, "run", false)

	shipped, err := ecosystem.Shipped()
	if err != nil {
		t.Fatal(err)
	}
	goEco, err := ecosystem.FromConfig("go", shipped["go"])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewDocker(DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), Docker: newFakeDocker(), Git: f.g, Ecosystems: []ecosystem.Ecosystem{goEco, goEco}}); err == nil {
		t.Error("NewDocker with one ecosystem listed twice did not fail")
	}
}
