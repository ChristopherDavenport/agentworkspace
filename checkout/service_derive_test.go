package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// newSvcDeriveFixture is a derive fixture whose source place has services (svcRequest): the
// derive fixture's docker under the services' fake.
func newSvcDeriveFixture(t *testing.T, maxHeld int) (*deriveFixture, *svcEngine) {
	t.Helper()
	f := newDockerFixture(t)
	state, err := resolvedDir(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ld := &localDocker{sweepDocker: newSweepDocker(&packDocker{fakeDocker: f.docker}), t: t, state: state}
	e := newSvcEngine()
	e.over = ld
	f.m.o.Docker = e
	f.m.o.Services = ServiceOptions{
		Caps:        agentworkspace.ServiceCaps{Images: []string{"example/db:1", "example/cache:1"}},
		ReadyWithin: 2 * time.Second, MaxHeld: max(maxHeld, 16*btoi(maxHeld == 0)),
	}
	made, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	df := &deriveFixture{dockerFixture: f, ld: ld, srcID: made.ID, srcDir: filepath.Join(state, made.ID)}
	for _, r := range mustManifest(t, df.srcDir).Repos {
		hostAlternates(t, r)
	}
	return df, e
}

func (e *svcEngine) names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for n := range e.containers {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (e *svcEngine) has(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.containers[name] != nil
}

func (e *svcEngine) hasNetwork(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.networks[name]
}

func (e *svcEngine) count(prefix string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func TestADerivedPlaceHasItsOwnServices(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	child := placePrefix + made.ID
	src := placePrefix + f.srcID
	for _, n := range []string{src + "-svc-db", src + "-svc-cache", child + "-svc-db", child + "-svc-cache"} {
		if !e.has(n) {
			t.Errorf("no container %s: have %v", n, e.names())
		}
	}
	if !e.hasNetwork(child+"-svc") || !e.hasNetwork(src+"-svc") {
		t.Errorf("networks: %s", e.left())
	}
	// The services start before the child's container, from the recorded ids, never a tag.
	runs := e.count("run -d --init --pull never --name " + child + "-svc-")
	if runs != 2 {
		t.Errorf("the child's services were run %d times", runs)
	}
	for _, c := range e.calls {
		if strings.HasPrefix(c, "run -d --init --pull never --name "+child) && !strings.Contains(c, "sha256:") {
			t.Errorf("a service is run by a tag: %s", c)
		}
	}
	if net, db, cache, place := e.index("network create"), e.index("run -d --init --pull never --name "+child+"-svc-db"), e.index("run -d --init --pull never --name "+child+"-svc-cache"), e.index("run -d --init --name "+child); db < 0 || cache < db || place < cache || net < 0 {
		t.Errorf("order: db %d, cache %d, place %d", db, cache, place)
	}
	if runs := e.inner.find("run -d --init --name " + child); len(runs) != 0 { // the place is the fallback's
		t.Logf("inner saw the place: %v", runs)
	}
	if got := made.Place.Services; len(got) != 2 || got[0].Name != "db" || got[0].State != agentworkspace.ServiceStateReady {
		t.Errorf("the statement's services = %+v", got)
	}
	if made.Place.Network == nil || made.Place.Network.Mode != agentworkspace.NetworkInternal {
		t.Errorf("network = %+v", made.Place.Network)
	}
	mf := mustManifest(t, f.childDir(made.ID))
	if mf.Services == nil || len(mf.Services.Services) != 2 || mf.Services.ImageIDs["db"] != "sha256:"+strings.Repeat("d", 64) || mf.Services.Starts["db"] != 1 {
		t.Errorf("manifest services = %+v", mf.Services)
	}
	// Each place's services are its own, by its id, and a second maker serves the child's.
	st, err := f.m.Services(ctx, made.ID)
	if err != nil || len(st) != 2 || st[0].Starts != 1 {
		t.Errorf("Services of the child = %+v, %v", st, err)
	}
	if _, err := f.m.RestartService(ctx, made.ID, "db"); err != nil {
		t.Fatal(err)
	}
	m2, err := NewDocker(f.m.o)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := m2.Services(ctx, made.ID); err != nil || st[0].Starts != 2 {
		t.Errorf("a second maker: %+v, %v", st, err)
	}
	if st, err := f.m.Services(ctx, f.srcID); err != nil || st[0].Starts != 1 {
		t.Errorf("the source's services = %+v, %v", st, err)
	}
}

func TestADerivedPlaceWithoutServices(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	before := e.names()
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{WithoutServices: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.names(), before) || len(made.Place.Services) != 0 {
		t.Errorf("containers %v, services %+v", e.names(), made.Place.Services)
	}
	if _, err := f.m.Services(ctx, made.ID); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services of the child: %v", err)
	}
	if mf := mustManifest(t, f.childDir(made.ID)); mf.Services != nil {
		t.Errorf("manifest services = %+v", mf.Services)
	}
	if runs := e.inner.find("--network " + placePrefix + made.ID + "-svc"); len(runs) != 0 {
		t.Errorf("the child joined a services network: %v", runs)
	}
}

func TestADeriveWhoseServicesPassTheCapIsRefusedAndLeavesNothing(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 4) // the source's two and one more place's two
	first, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	names, dirs := e.names(), dirNames(t, filepath.Dir(f.srcDir))
	_, err = f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err == nil || !strings.Contains(err.Error(), "holds 4 services and is allowed 4") {
		t.Fatalf("a derive past the cap: %v", err)
	}
	if !slices.Equal(e.names(), names) || !slices.Equal(dirNames(t, filepath.Dir(f.srcDir)), dirs) {
		t.Errorf("left behind: %v, %v", e.names(), dirNames(t, filepath.Dir(f.srcDir)))
	}
	// One without services is not past it, and dropping the first makes room.
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{WithoutServices: true}); err != nil {
		t.Errorf("a derive without services: %v", err)
	}
	if _, err := f.m.Drop(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{}); err != nil {
		t.Errorf("a derive after a drop: %v", err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestRestRemovesAChildsServicesAndReopenStartsThemFresh(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 4)
	made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	child := placePrefix + made.ID
	if err := f.m.Rest(ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if e.has(child+"-svc-db") || e.has(child+"-svc-cache") || !e.has(placePrefix+f.srcID+"-svc-db") {
		t.Errorf("after Rest: %v", e.names())
	}
	if !e.hasNetwork(child + "-svc") {
		t.Error("the network a stopped container points at was removed")
	}
	if _, err := f.m.Services(ctx, made.ID); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services of a resting place: %v", err)
	}
	// Its services no longer count: another place of two fits under the cap of four.
	other, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatalf("a derive while one rests: %v", err)
	}
	// Reopen counts them again: past the cap it is refused, and the place still rests.
	if _, err := f.m.Reopen(ctx, made.ID); err == nil || !strings.Contains(err.Error(), "allowed 4") {
		t.Fatalf("Reopen past the cap: %v", err)
	}
	if mf := mustManifest(t, f.childDir(made.ID)); mf.RestingSince.IsZero() {
		t.Error("a refused Reopen woke the place")
	}
	if _, err := f.m.Drop(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	reopened, err := f.m.Reopen(ctx, made.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !e.has(child+"-svc-db") || !e.has(child+"-svc-cache") || e.count("network create") != 3 {
		t.Errorf("after Reopen: %v, network creates %d", e.names(), e.count("network create"))
	}
	if got := reopened.Place.Services; len(got) != 2 || got[0].State != agentworkspace.ServiceStateReady {
		t.Errorf("the statement's services = %+v", got)
	}
	st, err := f.m.Services(ctx, made.ID)
	if err != nil || st[0].Starts != 2 || st[1].Starts != 2 {
		t.Errorf("starts after Reopen = %+v, %v", st, err)
	}
	if mf := mustManifest(t, f.childDir(made.ID)); mf.Services.Starts["db"] != 2 {
		t.Errorf("recorded starts = %v", mf.Services.Starts)
	}
}

func TestDropAndTheParentsEndRemoveAChildsServices(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	a, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Rest(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Drop(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if e.has(placePrefix+a.ID+"-svc-db") || e.hasNetwork(placePrefix+a.ID+"-svc") || !e.has(placePrefix+f.srcID+"-svc-db") {
		t.Errorf("after Drop: %s", e.left())
	}
	if _, err := f.m.Services(ctx, a.ID); err == nil {
		t.Error("a dropped place still has services")
	}
	// The parent ends with a resting child: nothing of any is left.
	if _, err := f.m.Abandon(ctx, f.srcID); err != nil {
		t.Fatal(err)
	}
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
