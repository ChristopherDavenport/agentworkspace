package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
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

// TestAnOrphansServicesEndAndReopenStartsThemFresh covers a derived place with services
// whose holder died with no Rest, reopened at once or swept first.
func TestAnOrphansServicesEndAndReopenStartsThemFresh(t *testing.T) {
	for _, swept := range []bool{false, true} {
		t.Run(fmt.Sprintf("swept %t", swept), func(t *testing.T) {
			ctx := context.Background()
			f, e := newSvcDeriveFixture(t, 0)
			made, err := f.m.Derive(ctx, f.srcID, agentworkspace.DeriveRequest{})
			if err != nil {
				t.Fatal(err)
			}
			child := placePrefix + made.ID
			orphan(t, f.m, made.ID)
			if swept {
				if _, err := f.m.Sweep(ctx); err != nil {
					t.Fatal(err)
				}
				if e.has(child+"-svc-db") || e.has(child+"-svc-cache") || !e.hasNetwork(child+"-svc") {
					t.Errorf("after the sweep: %v", e.names())
				}
			}
			if _, err := f.m.Reopen(ctx, made.ID); err != nil {
				t.Fatal(err)
			}
			if !e.has(child+"-svc-db") || !e.has(child+"-svc-cache") || e.count("network create") != 2 {
				t.Errorf("after Reopen: %v, network creates %d", e.names(), e.count("network create"))
			}
			st, err := f.m.Services(ctx, made.ID)
			if err != nil || st[0].Starts != 2 || st[1].Starts != 2 {
				t.Errorf("starts after Reopen = %+v, %v", st, err)
			}
		})
	}
}

func TestDropRemovesAPlacesServicesAndTheSourcesEndDoesNot(t *testing.T) {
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
	// The source ends and leaves what the resting place has; its drop leaves nothing.
	if _, err := f.m.Abandon(ctx, f.srcID); err != nil {
		t.Fatal(err)
	}
	if !e.hasNetwork(placePrefix+b.ID+"-svc") || e.hasNetwork(placePrefix+f.srcID+"-svc") {
		t.Errorf("after the source's end: %s", e.left())
	}
	if _, err := f.m.Drop(ctx, b.ID); err != nil {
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

// runStepsOf are the run step commands the localDocker played: the one-shot containers.
func runStepsOf(f *deriveFixture) []string {
	_, runs := execs(f)
	var out []string
	for _, r := range runs {
		if strings.Contains(r, "--rm") || strings.Contains(r, "--network") {
			out = append(out, r)
		}
	}
	return out
}

var svcPlan2 = agentworkspace.Plan{
	Build: []agentworkspace.PlanCommand{cmd("echo", "build")},
	Run:   []agentworkspace.PlanCommand{cmd("echo", "one"), cmd("echo", "two")},
}

func TestARunWithoutServicesIsAsItWas(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	res, err := f.m.Run(ctx, f.srcID, svcPlan2)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 0 {
		t.Errorf("services = %+v", res.Services)
	}
	for _, r := range runStepsOf(f) {
		if strings.Contains(r, "-svc") {
			t.Errorf("a step joined a services network: %s", r)
		}
		if !strings.Contains(r, "--network none") {
			t.Errorf("a step lacks network none: %s", r)
		}
	}
	if e.count("network create") != 1 { // the source's alone
		t.Errorf("networks made: %d", e.count("network create"))
	}
}

func TestARunWithServicesStartsItsOwnAfterTheBuildAndRemovesThem(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	src := placePrefix + f.srcID
	before := e.names()
	plan := svcPlan2
	plan.Services = []string{"cache"} // depends on db: both start, db first
	res, err := f.m.Run(ctx, f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 2 || res.Services[0].Name != "db" || res.Services[1].Name != "cache" ||
		res.Services[0].State != agentworkspace.ServiceStateReady || res.Services[1].State != agentworkspace.ServiceStateReady {
		t.Fatalf("RunResult.Services = %+v", res.Services)
	}
	// The place's own services are untouched, and the run's are gone.
	if !slices.Equal(e.names(), before) {
		t.Errorf("containers after the run: %v, before %v", e.names(), before)
	}
	for n := range e.networks {
		if n != src+"-svc" {
			t.Errorf("a network is left: %s", n)
		}
	}
	if len(e.volumes) != 0 {
		t.Errorf("volumes left: %v", e.volumes)
	}
	// The services started after the build container, by the recorded ids, under the
	// run's name, which is not the place's.
	build := e.index("run -d --init --name " + placePrefix) // the build step's container
	var starts []string
	for _, c := range e.calls {
		if strings.HasPrefix(c, "run -d --init --pull never --name ") && !strings.Contains(c, src+"-svc-") {
			starts = append(starts, c)
		}
	}
	if len(starts) != 2 || !strings.Contains(starts[0], "-svc-db ") || !strings.Contains(starts[1], "-svc-cache ") {
		t.Fatalf("the run's service starts = %q", starts)
	}
	for _, s := range starts {
		if !strings.Contains(s, "sha256:") || strings.Contains(s, "--name "+src) {
			t.Errorf("a run service: %s", s)
		}
	}
	if first := e.index(starts[0]); build < 0 || first < build {
		t.Errorf("the services started (%d) before the build container (%d)", first, build)
	}
	// Every run step joined the run's network and no other; the build step none.
	netName := ""
	for _, s := range starts {
		fields := strings.Fields(s)
		netName = fields[slices.Index(fields, "--network")+1]
	}
	if !strings.HasSuffix(netName, "-r-svc") || netName == src+"-svc" {
		t.Fatalf("the run's network = %q", netName)
	}
	steps := runStepsOf(f)
	if len(steps) != 2 {
		t.Fatalf("run steps = %q", steps)
	}
	for _, r := range steps {
		if !strings.Contains(r, "--network "+netName+" ") || strings.Contains(r, "--network none") {
			t.Errorf("a run step's network: %s", r)
		}
	}
	for _, b := range buildBoxes(f) {
		if strings.Contains(b, "-svc") {
			t.Errorf("the build step has services: %s", b)
		}
	}
	// ServiceRunner never shows the run's.
	if st, err := f.m.Services(ctx, f.srcID); err != nil || len(st) != 2 || st[0].Starts != 1 {
		t.Errorf("the place's Services = %+v, %v", st, err)
	}
	// The count is given back: another run fits.
	if _, err := f.m.Run(ctx, f.srcID, plan); err != nil {
		t.Errorf("a second run: %v", err)
	}
}

func TestARunNamingBadServicesIsRefusedBeforeAnythingStarts(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	calls := len(e.calls)
	for name, svcs := range map[string][]string{"unknown": {"web"}, "bad name": {"DB"}, "twice": {"db", "db"}} {
		plan := svcPlan2
		plan.Services = svcs
		if _, err := f.m.Run(ctx, f.srcID, plan); err == nil {
			t.Errorf("%s: a run was made", name)
		}
	}
	if e.count("network create") != 1 || e.count("run -d --init --pull never") != 2 {
		t.Errorf("something started: %d networks", e.count("network create"))
	}
	_ = calls
	// A place with no services refuses a list.
	pf := newPlanFixture(t)
	plan := svcPlan2
	plan.Services = []string{"db"}
	if _, err := pf.m.Run(ctx, pf.srcID, plan); err == nil || !strings.Contains(err.Error(), "the place has none") {
		t.Errorf("a place with no services: %v", err)
	}
}

func TestARunPastMaxHeldIsRefusedBeforeAnythingStarts(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 3) // the place's two, and room for one more
	plan := svcPlan2
	plan.Services = []string{"cache"} // two with its dependency
	_, err := f.m.Run(ctx, f.srcID, plan)
	if err == nil || !strings.Contains(err.Error(), "holds 2 services and is allowed 3") {
		t.Fatalf("Run = %v", err)
	}
	if e.count("network create") != 1 {
		t.Errorf("a network was made")
	}
	plan.Services = []string{"db"}
	if _, err := f.m.Run(ctx, f.srcID, plan); err != nil {
		t.Errorf("a run of one service: %v", err)
	}
}

func TestARunsServicesGoWhenAStepFails(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	before := e.names()
	plan := svcPlan2
	plan.Services = []string{"db"}
	plan.Run = []agentworkspace.PlanCommand{cmd("false"), cmd("echo", "two")}
	// The localDocker plays a command's exit from its argv; a cancelled context is the
	// timeout and the cancel paths.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.m.Run(cctx, f.srcID, plan); err == nil {
		t.Log("a cancelled run ended without an error")
	}
	if !slices.Equal(e.names(), before) || len(e.volumes) != 0 || len(e.networks) != 1 {
		t.Errorf("left after a cancelled run: %s", e.left())
	}
	plan.TimeoutSeconds = 1
	res, err := f.m.Run(ctx, f.srcID, plan)
	_ = res
	_ = err
	if !slices.Equal(e.names(), before) || len(e.networks) != 1 {
		t.Errorf("left after a run: %s", e.left())
	}
}

func TestSweepFindsACrashedRunsServices(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	// What a crash leaves: a run's services under its name, with no lock file.
	name := placePrefix + "0123456789ab-r"
	f.m.o.Services.Caps.AnyImage = true
	rp := &runPlace{id: "0123456789ab", src: mustManifest(t, f.srcDir)}
	rec, err := f.m.runServices(rp.src, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	rp.svc = rec
	if _, err := f.m.startRunServices(ctx, rp); err != nil {
		t.Fatal(err)
	}
	if !e.hasNetwork(name+"-svc") || !e.has(name+"-svc-db") {
		t.Fatalf("not started: %s", e.left())
	}
	lockDir, err := resolvedDir(f.m.o.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	cleared, err := container.SweepServices(ctx, container.WithDocker(e), container.WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cleared, name) || e.hasNetwork(name+"-svc") || e.has(name+"-svc-db") {
		t.Errorf("cleared %v: %s", cleared, e.left())
	}
	if !e.has(placePrefix + f.srcID + "-svc-db") {
		t.Error("the place's own services were swept")
	}
}

// A sweep that takes everything older than a nanosecond, run while a run's step executes,
// leaves the run's services: the run holds their lock. Once the run is over no lock file
// is left.
func TestASweepWhileARunExecutesLeavesItsServices(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	lockDir, err := resolvedDir(f.m.o.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	var swept, sweepCalls int
	var sweepErr error
	var during []string
	e.onCall = func(args []string) {
		// The run's step is the container that joins the run's network without being a service.
		j := strings.Join(args, " ")
		if sweepCalls > 0 || len(args) == 0 || (args[0] != "run" && args[0] != "create") ||
			!strings.Contains(j, "-r-svc") || strings.Contains(j, "-svc-") {
			return
		}
		sweepCalls++
		cleared, serr := container.SweepServices(ctx, container.WithDocker(e), container.WithLockDir(lockDir),
			container.WithServiceOrphanAge(time.Nanosecond))
		swept, sweepErr = len(cleared), serr
		during = e.names()
	}
	plan := svcPlan2
	plan.Services = []string{"db"}
	if _, err := f.m.Run(ctx, f.srcID, plan); err != nil {
		t.Fatal(err)
	}
	if sweepCalls == 0 {
		t.Fatal("the hook never saw the run's step start")
	}
	if sweepErr != nil || swept != 0 {
		t.Errorf("a sweep during the run cleared %d, err %v", swept, sweepErr)
	}
	if !slices.ContainsFunc(during, func(n string) bool { return strings.HasSuffix(n, "-r-svc-db") }) {
		t.Errorf("the run's service was gone during the run: %v", during)
	}
	left, _ := filepath.Glob(filepath.Join(lockDir, "*-r.lock"))
	if len(left) != 0 {
		t.Errorf("lock files left after the run: %v", left)
	}
}

// A run whose process died holds no lock: its services are swept once old.
func TestACrashedRunsServicesAreSweptAfterTheOrphanAge(t *testing.T) {
	ctx := context.Background()
	f, e := newSvcDeriveFixture(t, 0)
	name := placePrefix + "0123456789ab-r"
	rp := &runPlace{id: "0123456789ab", src: mustManifest(t, f.srcDir)}
	rec, err := f.m.runServices(rp.src, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	rp.svc = rec
	lockDir, err := resolvedDir(f.m.o.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	release, err := container.LockServices(name, container.WithLockDir(lockDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := container.LockServices(name, container.WithLockDir(lockDir)); !errors.Is(err, container.ErrLocked) {
		t.Errorf("a second lock: %v", err)
	}
	if _, err := f.m.startRunServices(ctx, rp); err != nil {
		t.Fatal(err)
	}
	cleared, err := container.SweepServices(ctx, container.WithDocker(e), container.WithLockDir(lockDir), container.WithServiceOrphanAge(time.Nanosecond))
	if err != nil || len(cleared) != 0 || !e.has(name+"-svc-db") {
		t.Fatalf("held: cleared %v, err %v: %s", cleared, err, e.left())
	}
	release()
	release()
	if _, err := os.Stat(filepath.Join(lockDir, name+".lock")); err == nil {
		t.Error("the lock file is left after release")
	}
	cleared, err = container.SweepServices(ctx, container.WithDocker(e), container.WithLockDir(lockDir), container.WithServiceOrphanAge(time.Nanosecond))
	if err != nil || !slices.Contains(cleared, name) || e.has(name+"-svc-db") {
		t.Errorf("released: cleared %v, err %v: %s", cleared, err, e.left())
	}
}
