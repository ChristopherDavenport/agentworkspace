package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// svcEngine is the fake docker of the services tests: the fake the other tests use for
// the place, and a small stateful docker for what a place's services make (containers,
// the network, volumes) and for the service images. Every call is recorded in order.
type svcEngine struct {
	inner *fakeDocker
	// over, when set, answers what the services' fake does not, in place of inner.
	over container.Docker

	mu         sync.Mutex
	calls      []string
	containers map[string]*svcContainer // by name
	networks   map[string]bool
	volumes    map[string]bool
	images     map[string]string // service image reference -> content id
	stuckOnRun string            // containers run from now on whose name ends so never become ready
	neverReady string            // a service whose healthcheck never passes, by the end of its container name
	nextID     int
	ownerSeen  string
	// onCall, when set, is called with the arguments of every docker call before it is
	// answered, with no lock held.
	onCall func(args []string)
}

type svcContainer struct {
	id, name string
	labels   map[string]string
	hasCheck bool
	inspects int
	stuck    bool // a healthcheck that never passes, for a container made after stuckOnRun was set
}

const svcOwnerLabel = "io.github.christopherdavenport.agentworkspace.container.owner"

func newSvcEngine() *svcEngine {
	return &svcEngine{
		inner: newFakeDocker(), containers: map[string]*svcContainer{}, networks: map[string]bool{}, volumes: map[string]bool{},
		images: map[string]string{"example/db:1": "sha256:" + strings.Repeat("d", 64), "example/cache:1": "sha256:" + strings.Repeat("c", 64)},
	}
}

func (e *svcEngine) empty() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.containers) == 0 && len(e.networks) == 0 && len(e.volumes) == 0
}

func (e *svcEngine) left() string {
	return fmt.Sprintf("containers %v networks %v volumes %v", slices.Sorted(maps.Keys(e.containers)), slices.Sorted(maps.Keys(e.networks)), slices.Sorted(maps.Keys(e.volumes)))
}

func (e *svcEngine) index(prefix string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.IndexFunc(e.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

func svcLabels(args []string) map[string]string {
	m := map[string]string{}
	for i, a := range args {
		if a == "--label" && i+1 < len(args) {
			k, v, _ := strings.Cut(args[i+1], "=")
			m[k] = v
		}
	}
	return m
}

func svcFilters(args []string) (name string, labels map[string]string) {
	labels = map[string]string{}
	for i, a := range args {
		if a == "--filter" && i+1 < len(args) {
			k, v, _ := strings.Cut(args[i+1], "=")
			if k == "name" {
				name = strings.TrimSuffix(strings.TrimPrefix(v, "^"), "$")
			} else {
				lk, lv, _ := strings.Cut(v, "=")
				labels[lk] = lv
			}
		}
	}
	return name, labels
}

func svcHas(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || (v != "" && got != v) {
			return false
		}
	}
	return true
}

func (e *svcEngine) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return e.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (e *svcEngine) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	joined := strings.Join(args, " ")
	if e.onCall != nil {
		e.onCall(args)
	}
	e.mu.Lock()
	e.calls = append(e.calls, joined)
	exit, handled := e.handle(args, joined, stdout, stderr)
	e.mu.Unlock()
	if handled {
		return exit, nil
	}
	if e.over != nil {
		return e.over.Run(ctx, args, stdin, stdout, stderr)
	}
	return e.inner.Run(ctx, args, stdin, stdout, stderr)
}

func (e *svcEngine) byIDorName(s string) *svcContainer {
	if c := e.containers[s]; c != nil {
		return c
	}
	for _, c := range e.containers {
		if c.id == s {
			return c
		}
	}
	return nil
}

// handle answers the commands about services; any other is the place's, for the inner fake.
func (e *svcEngine) handle(args []string, joined string, stdout, stderr io.Writer) (int, bool) {
	no := func(msg string) (int, bool) {
		io.WriteString(stderr, msg+"\n")
		return 1, true
	}
	last := args[len(args)-1]
	if o := svcLabels(args)[svcOwnerLabel]; o != "" {
		e.ownerSeen = o
	}
	switch {
	case strings.Contains(joined, "{{json .Created}}") || strings.Contains(joined, "{{json .CreatedAt}}"):
		io.WriteString(stdout, "\"2020-01-01T00:00:00Z\"\n")
		return 0, true
	case args[0] == "version":
		io.WriteString(stdout, "28.1.0\n")
		return 0, true
	case args[0] == "image" && args[1] == "inspect":
		if strings.Contains(joined, "json .Config.Volumes") {
			io.WriteString(stdout, "null\n")
			return 0, true
		}
		if id, ok := e.images[last]; ok {
			io.WriteString(stdout, id+"\n")
			return 0, true
		}
		if strings.HasPrefix(last, "example/gone") {
			return no("Error: No such image: " + last)
		}
	case args[0] == "run" && strings.Contains(joined, "--pull never"):
		name := args[slices.Index(args, "--name")+1]
		net := args[slices.Index(args, "--network")+1]
		if !e.networks[net] {
			return no("network " + net + " not found")
		}
		e.nextID++
		e.containers[name] = &svcContainer{id: fmt.Sprintf("%064d", 7000+e.nextID), name: name, labels: svcLabels(args), hasCheck: slices.Contains(args, "--health-cmd"),
			stuck: e.stuckOnRun != "" && strings.HasSuffix(name, e.stuckOnRun)}
		fmt.Fprintln(stdout, e.containers[name].id)
		return 0, true
	case args[0] == "network" && args[1] != "connect" && strings.Contains(joined, "-svc"):
		switch args[1] {
		case "create":
			e.networks[last] = true
		case "inspect":
			if strings.Contains(joined, "{{.Internal}}") {
				fmt.Fprintln(stdout, "true false")
			} else {
				fmt.Fprintln(stdout, "isolated")
			}
		case "ls":
			for n := range e.networks {
				if strings.Contains(joined, "{{.ID}}") {
					fmt.Fprintf(stdout, "net-%s\t%s\t%s\n", n, n, e.owner())
				} else {
					fmt.Fprintln(stdout, n)
				}
			}
		case "rm":
			delete(e.networks, strings.TrimPrefix(last, "net-"))
		}
		return 0, true
	case args[0] == "volume" && (strings.Contains(joined, "-vol-") || strings.Contains(joined, "service")):
		switch args[1] {
		case "create":
			e.volumes[last] = true
		case "ls":
			name, _ := svcFilters(args)
			for v := range e.volumes {
				if strings.Contains(joined, "--format") {
					if name == "" || v == name {
						fmt.Fprintf(stdout, "%s\t%s\n", v, e.owner())
					}
				} else {
					fmt.Fprintln(stdout, v)
				}
			}
		case "rm":
			delete(e.volumes, last)
		}
		return 0, true
	case args[0] == "ps" && (strings.Contains(joined, "-svc-") || strings.Contains(joined, "service")):
		name, labels := svcFilters(args)
		for _, n := range slices.Sorted(maps.Keys(e.containers)) {
			c := e.containers[n]
			if (name != "" && n != name) || !svcHas(c.labels, labels) {
				continue
			}
			if !strings.Contains(joined, "{{.Names}}") && strings.Contains(joined, `{{.Label "io.github.christopherdavenport.agentworkspace.container.service.place"}}`) {
				fmt.Fprintln(stdout, c.labels["io.github.christopherdavenport.agentworkspace.container.service.place"])
				continue
			}
			fmt.Fprintf(stdout, "%s\t%s\trunning\t%s\t%s\n", n, c.id, c.labels["io.github.christopherdavenport.agentworkspace.container"], c.labels[svcOwnerLabel])
		}
		return 0, true
	case args[0] == "inspect" && strings.Contains(joined, "json .State"):
		c := e.byIDorName(last)
		if c == nil {
			return no("Error: No such container: " + last)
		}
		c.inspects++
		health := map[string]any{"Status": "healthy"}
		if c.stuck || (e.neverReady != "" && strings.HasSuffix(c.name, e.neverReady)) {
			health["Status"] = "starting"
		}
		st := map[string]any{"Status": "running", "Running": true, "StartedAt": "2026-12-19T10:00:00Z"}
		if c.hasCheck {
			st["Health"] = health
		}
		b, _ := json.Marshal(st)
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", b, c.labels[svcOwnerLabel], c.labels["io.github.christopherdavenport.agentworkspace.container.service"], c.labels["io.github.christopherdavenport.agentworkspace.container.service.place"])
		return 0, true
	case args[0] == "rm" && e.byIDorName(last) != nil:
		delete(e.containers, e.byIDorName(last).name)
		return 0, true
	case (args[0] == "restart" || args[0] == "start" || args[0] == "logs") && e.containers[last] != nil:
		return 0, true
	case args[0] == "inspect" && e.byIDorName(last) != nil:
		c := e.byIDorName(last)
		lb, _ := json.Marshal(c.labels)
		fmt.Fprintf(stdout, "/%s\t%s\ttrue\t%s\n", c.name, c.id, lb)
		return 0, true
	}
	return 0, false
}

func (e *svcEngine) owner() string { return e.ownerSeen }

// svcFixture is a maker over the engine, with services allowed from the two test images.
type svcFixture struct {
	*dockerFixture
	e    *svcEngine
	m    *DockerMaker
	opts DockerOptions
}

func newSvcFixture(t *testing.T, mod func(*DockerOptions)) *svcFixture {
	t.Helper()
	base := newDockerFixture(t)
	e := newSvcEngine()
	root := filepath.Dir(base.state)
	opts := DockerOptions{
		StateDir: base.state, LockDir: filepath.Join(root, "lock"), User: currentUser(), Docker: e, Git: base.g,
		ResolveCache: resolveTo(nil),
		Services: ServiceOptions{
			Caps:        agentworkspace.ServiceCaps{Images: []string{"example/db:1", "example/cache:1"}},
			ReadyWithin: 2 * time.Second,
		},
	}
	if mod != nil {
		mod(&opts)
	}
	m, err := NewDocker(opts)
	if err != nil {
		t.Fatal(err)
	}
	return &svcFixture{dockerFixture: base, e: e, m: m, opts: opts}
}

func svcRequest(loc string) agentworkspace.MakeRequest {
	r := makeRequest(loc)
	r.Services = []agentworkspace.Service{
		{Name: "db", Image: "example/db:1", Expose: []int{5432}, Healthcheck: &agentworkspace.ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "true"}}},
		{Name: "cache", Image: "example/cache:1", DependsOn: []agentworkspace.ServiceDependency{{Name: "db", Condition: agentworkspace.ServiceHealthy}}},
	}
	return r
}

func TestMakeWithServicesStartsThemBeforeThePlace(t *testing.T) {
	f := newSvcFixture(t, nil)
	made, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	// The services' network, then each service in order, then the place's container.
	net, db, cache, place := f.e.index("network create"), f.e.index("run -d --init --pull never --name "+placePrefix+made.ID+"-svc-db"),
		f.e.index("run -d --init --pull never --name "+placePrefix+made.ID+"-svc-cache"), f.e.index("run -d --init --name "+placePrefix+made.ID)
	if net < 0 || db < net || cache < db || place < cache {
		t.Errorf("order: network %d, db %d, cache %d, place %d", net, db, cache, place)
	}
	runs := f.e.inner.find("run -d --init --name")
	if len(runs) != 1 || !strings.Contains(runs[0], "--network "+placePrefix+made.ID+"-svc") {
		t.Errorf("the place's run = %q", runs)
	}
	// What is recorded: the services as given, and the image ids.
	mf, err := ReadManifest(filepath.Join(f.state, made.ID))
	if err != nil {
		t.Fatal(err)
	}
	if mf.Services == nil || len(mf.Services.Services) != 2 || mf.Services.ImageIDs["db"] != "sha256:"+strings.Repeat("d", 64) {
		t.Errorf("manifest services = %+v", mf.Services)
	}
	for _, c := range f.e.calls {
		if strings.HasPrefix(c, "run -d --init --pull never") && !strings.Contains(c, "sha256:") {
			t.Errorf("a service is run by a tag: %s", c)
		}
	}
	// The statement lists them, and says the network.
	if got := made.Place.Services; len(got) != 2 || got[0].Name != "db" || got[0].State != agentworkspace.ServiceStateReady || !slices.Equal(got[0].Expose, []int{5432}) {
		t.Errorf("place services = %+v", got)
	}
	if made.Place.Network == nil || made.Place.Network.Mode != agentworkspace.NetworkInternal {
		t.Errorf("network = %+v", made.Place.Network)
	}
	if err := made.Place.Validate(); err != nil {
		t.Errorf("the statement does not validate: %v", err)
	}
	st, err := f.m.Services(context.Background(), made.ID)
	if err != nil || len(st) != 2 || st[1].Name != "cache" || st[0].Image != "example/db:1" || !slices.Equal(st[0].Dependents, []string{"cache"}) {
		t.Errorf("Services = %+v, %v", st, err)
	}
}

func TestAPlaceWithNoServicesHasTheStatementItHadBefore(t *testing.T) {
	f := newSvcFixture(t, nil)
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(made.Place)
	if strings.Contains(string(b), "services") || strings.Contains(string(b), "internal") || made.Place.Network.Mode != agentworkspace.NetworkNone {
		t.Errorf("statement = %s", b)
	}
	if _, err := f.m.Services(context.Background(), made.ID); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services of a place with none: %v", err)
	}
	if _, err := f.m.Services(context.Background(), "000000000000"); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services of an unknown place: %v", err)
	}
}

func TestMakeWithServicesRefusesAndLeavesNothing(t *testing.T) {
	cases := map[string]struct {
		mod func(*agentworkspace.MakeRequest)
		opt func(*DockerOptions)
	}{
		"an image not listed":  {mod: func(r *agentworkspace.MakeRequest) { r.Services[0].Image = "example/other:1" }},
		"an image not on host": {mod: func(r *agentworkspace.MakeRequest) { r.Services[1].Image = "example/gone:1" }, opt: func(o *DockerOptions) { o.Services.Caps.Images = append(o.Services.Caps.Images, "example/gone:1") }},
		"past MaxHeld":         {opt: func(o *DockerOptions) { o.Services.MaxHeld = 1 }},
		"a persistent place":   {mod: func(r *agentworkspace.MakeRequest) { r.Persistent = true }},
		"no image list at all": {opt: func(o *DockerOptions) { o.Services.Caps.Images = nil }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSvcFixture(t, c.opt)
			req := svcRequest(f.ws)
			if c.mod != nil {
				c.mod(&req)
			}
			_, err := f.m.Make(context.Background(), req)
			if err == nil {
				t.Fatal("no error")
			}
			t.Log(err)
			if !f.e.empty() {
				t.Errorf("left: %s", f.e.left())
			}
			if ents, _ := stateEntries(f.state); len(ents) != 0 {
				t.Errorf("the state directory holds %d entries", len(ents))
			}
			if f.e.index("network create") >= 0 {
				t.Error("docker made a network")
			}
		})
	}
}

func TestMakeFailsWhenAServiceIsNeverReady(t *testing.T) {
	f := newSvcFixture(t, func(o *DockerOptions) { o.Services.ReadyWithin = 300 * time.Millisecond })
	f.e.neverReady = "-svc-db"
	_, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err == nil || !strings.Contains(err.Error(), "db") {
		t.Fatalf("err = %v", err)
	}
	if !f.e.empty() {
		t.Errorf("left: %s", f.e.left())
	}
	if ents, _ := stateEntries(f.state); len(ents) != 0 {
		t.Errorf("the state directory holds %d entries", len(ents))
	}
}

func TestAnotherMakerServesAPlacesServices(t *testing.T) {
	f := newSvcFixture(t, nil)
	made, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	// A second maker over the same state directory, as another process would be; the
	// image behind the reference moved on since.
	m2, err := NewDocker(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	f.e.mu.Lock()
	f.e.images["example/db:1"] = "sha256:" + strings.Repeat("f", 64)
	f.e.mu.Unlock()
	ctx := context.Background()
	st, err := m2.Services(ctx, made.ID)
	if err != nil || len(st) != 2 {
		t.Fatalf("Services = %+v, %v", st, err)
	}
	if _, err := m2.ServiceLogs(ctx, made.ID, "db", agentworkspace.ServiceLogOptions{}); err != nil {
		t.Errorf("ServiceLogs: %v", err)
	}
	if _, err := m2.ServiceLogs(ctx, made.ID, "nope", agentworkspace.ServiceLogOptions{}); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("ServiceLogs of an unknown service: %v", err)
	}
	if _, err := m2.RestartService(ctx, made.ID, "db"); err != nil {
		t.Fatal(err)
	}
	// The restart ran the image the place was made with, not the one the tag names now.
	runs := 0
	for _, c := range f.e.calls {
		if strings.HasPrefix(c, "run -d --init --pull never") && strings.Contains(c, "--name "+placePrefix+made.ID+"-svc-db") {
			runs++
			if !strings.Contains(c, "sha256:"+strings.Repeat("d", 64)) {
				t.Errorf("run = %s", c)
			}
		}
	}
	if runs != 2 {
		t.Errorf("db was run %d times", runs)
	}
}

func TestAbandonRemovesTheServices(t *testing.T) {
	f := newSvcFixture(t, nil)
	made, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	// The place's container is the inner fake's, which holds no real one: Close of it asks
	// docker to remove it, and then the services by label.
	if _, err := f.m.Abandon(context.Background(), made.ID); err != nil {
		t.Fatal(err)
	}
	if !f.e.empty() {
		t.Errorf("left: %s", f.e.left())
	}
	if _, err := f.m.Services(context.Background(), made.ID); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services after Abandon: %v", err)
	}
	// The services no longer count against MaxHeld: a maker held to two makes another place.
	f2 := newSvcFixture(t, func(o *DockerOptions) { o.Services.MaxHeld = 2 })
	made2, err := f2.m.Make(context.Background(), svcRequest(f2.ws))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.m.Make(context.Background(), svcRequest(f2.ws)); err == nil {
		t.Error("a second place of two services was made past MaxHeld")
	}
	if _, err := f2.m.Abandon(context.Background(), made2.ID); err != nil {
		t.Fatal(err)
	}
}

func TestReturnRemovesTheServices(t *testing.T) {
	f := newSvcFixture(t, nil)
	made, err := f.m.Make(context.Background(), svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Return(context.Background(), made.ID); err != nil {
		t.Fatal(err)
	}
	if !f.e.empty() {
		t.Errorf("left: %s", f.e.left())
	}
	if _, err := f.m.Services(context.Background(), made.ID); !errors.Is(err, agentworkspace.ErrNoService) {
		t.Errorf("Services after Return: %v", err)
	}
}

func TestAnotherMakerReportsTheSameStarts(t *testing.T) {
	f := newSvcFixture(t, nil)
	ctx := context.Background()
	made, err := f.m.Make(ctx, svcRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RestartService(ctx, made.ID, "cache"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RestartService(ctx, made.ID, "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RestartService(ctx, made.ID, "db"); err != nil {
		t.Fatal(err)
	}
	m2, err := NewDocker(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	st, err := m2.Services(ctx, made.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st[0].Name != "db" || st[0].Starts != 3 || st[1].Name != "cache" || st[1].Starts != 2 {
		t.Errorf("starts = %d (db) %d (cache), want 3 and 2", st[0].Starts, st[1].Starts)
	}
	// A restart through the second maker counts on from there.
	if r, err := m2.RestartService(ctx, made.ID, "db"); err != nil || r.Starts != 4 {
		t.Errorf("restart = %+v, %v", r, err)
	}
}

func TestAMakerRefusesAServiceWaitOverTheBound(t *testing.T) {
	f := newDockerFixture(t)
	_, err := NewDocker(DockerOptions{
		StateDir: f.state, LockDir: filepath.Join(filepath.Dir(f.state), "lock"), User: currentUser(), Docker: f.docker, Git: f.g,
		ResolveCache: resolveTo(nil),
		Services:     ServiceOptions{ReadyWithin: container.MaxServiceReadyWithin + time.Second},
	})
	if err == nil || !strings.Contains(err.Error(), "ReadyWithin") {
		t.Errorf("NewDocker = %v", err)
	}
}
