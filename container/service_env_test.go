package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// engine is a docker that keeps the containers, networks and volumes a service environment
// makes, answers the commands it asks, and records every call. It is an EnvDocker, and
// keeps the environment each call was given.
type engine struct {
	mu         sync.Mutex
	containers map[string]*engContainer // by name
	networks   map[string]map[string]string
	volumes    map[string]map[string]string
	calls      []string
	envs       [][]string
	order      []string // names of containers in the order they were run
	failRun    map[string]string
	exitOnRun  map[string]int  // a container that runs and exits at once, by name
	healthy    map[string]int  // inspects before a container with a healthcheck is healthy
	unhealthy  map[string]bool // a container that never becomes healthy
	nextID     int
	// openNetworks makes the networks created not internal, as a network made by another hand.
	openNetworks bool
}

type engContainer struct {
	id, name string
	labels   map[string]string
	running  bool
	exit     int
	health   string // "" none, "starting", "healthy", "unhealthy"
	inspects int
	logs     string
	hasCheck bool
	nets     []string // the networks it is on, by name
}

func newEngine() *engine {
	return &engine{
		containers: map[string]*engContainer{}, networks: map[string]map[string]string{}, volumes: map[string]map[string]string{},
		failRun: map[string]string{}, exitOnRun: map[string]int{}, healthy: map[string]int{}, unhealthy: map[string]bool{},
	}
}

func (e *engine) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return e.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

// labelsOf are the --label flags of args.
func labelsOf(args []string) map[string]string {
	m := map[string]string{}
	for i, a := range args {
		if a == "--label" && i+1 < len(args) {
			k, v, _ := strings.Cut(args[i+1], "=")
			m[k] = v
		}
	}
	return m
}

// filters are the --filter flags of args: names and labels.
func filters(args []string) (name string, labels map[string]string) {
	labels = map[string]string{}
	for i, a := range args {
		if a != "--filter" || i+1 >= len(args) {
			continue
		}
		k, v, _ := strings.Cut(args[i+1], "=")
		switch k {
		case "name":
			name = v
		case "label":
			lk, lv, _ := strings.Cut(v, "=")
			labels[lk] = lv
		}
	}
	return name, labels
}

func nameMatches(filter, name string) bool {
	if filter == "" {
		return true
	}
	if exact, ok := strings.CutPrefix(filter, "^"); ok {
		return strings.TrimSuffix(exact, "$") == name
	}
	return strings.Contains(name, filter)
}

func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || (v != "" && got != v) { // a filter with no value is a presence test
			return false
		}
	}
	return true
}

func (e *engine) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, strings.Join(args, " "))
	e.envs = append(e.envs, slices.Clone(env))
	fail := func(msg string) (int, error) {
		io.WriteString(stderr, msg+"\n")
		return 1, nil
	}
	if len(args) == 0 {
		return fail("no command")
	}
	switch args[0] {
	case "context":
		io.WriteString(stdout, unixEndpoint+"\n")
	case "stop":
		c := e.byNameOrID(args[len(args)-1])
		if c == nil {
			return fail("Error: No such container: " + args[len(args)-1])
		}
		c.running = false
	case "version":
		io.WriteString(stdout, "28.1.0\n")
	case "run":
		return e.run(args, stdout, stderr)
	case "ps":
		nameF, labelF := filters(args)
		onNet := ""
		for _, a := range args {
			if n, ok := strings.CutPrefix(a, "network="); ok {
				onNet = n
			}
		}
		format := "{{.ID}}"
		if i := slices.Index(args, "--format"); i >= 0 {
			format = args[i+1]
		}
		for _, name := range slices.Sorted(maps.Keys(e.containers)) {
			c := e.containers[name]
			if !nameMatches(nameF, name) || !hasLabels(c.labels, labelF) || onNet != "" && !slices.Contains(c.nets, onNet) {
				continue
			}
			state := "exited"
			if c.running {
				state = "running"
			}
			switch {
			case strings.Contains(format, "{{.Names}}"):
				fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\n", name, c.id, state, c.labels[label], c.labels[OwnerLabel])
			case strings.Contains(format, groupMemberLabel):
				fmt.Fprintln(stdout, c.labels[groupMemberLabel])
			case format == "{{.ID}}":
				fmt.Fprintln(stdout, c.id)
			case strings.Contains(format, servicePlaceLabel):
				fmt.Fprintln(stdout, c.labels[servicePlaceLabel])
			}
		}
	case "inspect":
		name := args[len(args)-1]
		c := e.byNameOrID(name)
		if c == nil {
			return fail("Error: No such container: " + name)
		}
		format := args[slices.Index(args, "--format")+1:][0]
		if i := slices.Index(args, "-f"); i >= 0 {
			format = args[i+1]
		}
		switch format {
		case "{{.State.Running}} {{.State.Status}}":
			fmt.Fprintf(stdout, "%v running\n", c.running)
			return 0, nil
		case "{{.Image}}":
			fmt.Fprintln(stdout, "sha256:"+strings.Repeat("a", 64))
			return 0, nil
		}
		if format == "{{json .Created}}" {
			fmt.Fprintln(stdout, `"2020-01-01T00:00:00Z"`)
			break
		}
		if strings.Contains(format, "json .State") {
			c.inspects++
			if c.hasCheck && c.health == "starting" && !e.unhealthy[c.name] && c.inspects > e.healthy[c.name] {
				c.health = "healthy"
			}
			st := map[string]any{"Status": "exited", "Running": c.running, "ExitCode": c.exit, "StartedAt": "2026-12-19T10:00:00Z"}
			if c.running {
				st["Status"] = "running"
			}
			if c.hasCheck {
				h := c.health
				if e.unhealthy[c.name] && c.running {
					h = "unhealthy"
				}
				st["Health"] = map[string]any{"Status": h, "Log": []map[string]string{{"Output": "pg \x1b[31mnot ready\x00"}}}
			}
			b, _ := json.Marshal(st)
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", b, c.labels[OwnerLabel], c.labels[serviceLabel], c.labels[servicePlaceLabel])
			break
		}
		lb, _ := json.Marshal(c.labels)
		fmt.Fprintf(stdout, "/%s\t%s\t%v\t%s\n", c.name, c.id, c.running, lb)
	case "rm":
		c := e.byNameOrID(args[len(args)-1])
		if c == nil {
			return fail("Error: No such container: " + args[len(args)-1])
		}
		delete(e.containers, c.name)
	case "restart", "start":
		c := e.containers[args[len(args)-1]]
		if c == nil {
			return fail("Error: No such container: " + args[len(args)-1])
		}
		c.running, c.exit = true, 0
		if c.hasCheck {
			c.health, c.inspects = "starting", 0
		}
	case "logs":
		c := e.containers[args[len(args)-1]]
		if c == nil {
			return fail("Error: No such container: " + args[len(args)-1])
		}
		io.WriteString(stdout, c.logs)
	case "network":
		if args[1] == "inspect" && slices.Contains(args, "{{json .Created}}") {
			fmt.Fprintln(stdout, `"2020-01-01T00:00:00Z"`)
			break
		}
		return e.network(args, stdout, stderr)
	case "volume":
		if args[1] == "inspect" {
			fmt.Fprintln(stdout, "2020-01-01T00:00:00Z")
			break
		}
		return e.volume(args, stdout, stderr)
	default:
		return fail("engine: unknown command " + strings.Join(args, " "))
	}
	return 0, nil
}

func (e *engine) byNameOrID(s string) *engContainer {
	if c, ok := e.containers[s]; ok {
		return c
	}
	for _, c := range e.containers {
		if c.id == s {
			return c
		}
	}
	return nil
}

func (e *engine) run(args []string, stdout, stderr io.Writer) (int, error) {
	name := args[slices.Index(args, "--name")+1]
	if msg, ok := e.failRun[name]; ok {
		io.WriteString(stderr, msg+"\n")
		return 125, nil
	}
	var nets []string
	for i, a := range args {
		if a != "--network" {
			continue
		}
		net, _, _ := strings.Cut(strings.TrimPrefix(args[i+1], "name="), ",")
		if _, ok := e.networks[net]; !ok {
			io.WriteString(stderr, "Error response from daemon: network "+net+" not found\n")
			return 125, nil
		}
		nets = append(nets, net)
	}
	e.nextID++
	c := &engContainer{id: fmt.Sprintf("%064d", e.nextID), name: name, labels: labelsOf(args), running: true, hasCheck: slices.Contains(args, "--health-cmd"), nets: nets}
	if c.hasCheck {
		c.health = "starting"
	}
	if code, ok := e.exitOnRun[name]; ok {
		c.running, c.exit, c.logs = false, code, "2026-12-19T10:00:00.000000000Z boom: could not open file\n"
	}
	e.containers[name] = c
	e.order = append(e.order, name)
	fmt.Fprintln(stdout, c.id)
	return 0, nil
}

func (e *engine) network(args []string, stdout, stderr io.Writer) (int, error) {
	switch args[1] {
	case "create":
		name := args[len(args)-1]
		if _, ok := e.networks[name]; ok {
			io.WriteString(stderr, "network with name "+name+" already exists\n")
			return 1, nil
		}
		e.networks[name] = labelsOf(args)
		e.networks[name]["gateway"] = "isolated"
		if e.openNetworks {
			e.networks[name]["open"] = "1"
		}
		fmt.Fprintln(stdout, "net-"+name)
	case "inspect":
		n, ok := e.networks[args[len(args)-1]]
		if !ok {
			io.WriteString(stderr, "Error: No such network: "+args[len(args)-1]+"\n")
			return 1, nil
		}
		if slices.Contains(args, "{{.Internal}} {{.EnableIPv6}}") {
			if n["open"] != "" {
				fmt.Fprintln(stdout, "false false")
			} else {
				fmt.Fprintln(stdout, "true false")
			}
			break
		}
		fmt.Fprintln(stdout, n["gateway"])
	case "ls":
		nameF, labelF := filters(args)
		for _, name := range slices.Sorted(maps.Keys(e.networks)) {
			if nameMatches(nameF, name) && hasLabels(e.networks[name], labelF) {
				switch format := args[slices.Index(args, "--format")+1]; {
				case strings.Contains(format, ".Label"):
					fmt.Fprintf(stdout, "net-%s\t%s\t%s\n", name, name, e.networks[name][OwnerLabel])
				case strings.Contains(format, ".ID"):
					fmt.Fprintf(stdout, "net-%s %s\n", name, name)
				default:
					fmt.Fprintln(stdout, name)
				}
			}
		}
	case "disconnect":
		c := e.byNameOrID(args[3])
		if c == nil || !slices.Contains(c.nets, args[2]) {
			io.WriteString(stderr, "Error response from daemon: container "+args[3]+" is not connected to network "+args[2]+"\n")
			return 1, nil
		}
		c.nets = slices.DeleteFunc(c.nets, func(n string) bool { return n == args[2] })
	case "rm":
		name := strings.TrimPrefix(args[2], "net-")
		if _, ok := e.networks[name]; !ok {
			io.WriteString(stderr, "Error: No such network: "+name+"\n")
			return 1, nil
		}
		for _, c := range e.containers {
			if c.running && strings.HasSuffix(name, groupSuffix) && slices.Contains(c.nets, name) ||
				c.labels[servicePlaceLabel] != "" && ServiceNetworkName(c.labels[servicePlaceLabel]) == name {
				io.WriteString(stderr, "network "+name+" has active endpoints\n")
				return 1, nil
			}
		}
		delete(e.networks, name)
	default:
		return 1, errors.New("engine: unknown network command")
	}
	return 0, nil
}

func (e *engine) volume(args []string, stdout, stderr io.Writer) (int, error) {
	switch args[1] {
	case "create":
		e.volumes[args[len(args)-1]] = labelsOf(args)
		fmt.Fprintln(stdout, args[len(args)-1])
	case "ls":
		nameF, labelF := filters(args)
		for _, name := range slices.Sorted(maps.Keys(e.volumes)) {
			if !nameMatches(nameF, name) || !hasLabels(e.volumes[name], labelF) {
				continue
			}
			if i := slices.Index(args, "--format"); i >= 0 {
				fmt.Fprintf(stdout, "%s\t%s\n", name, e.volumes[name][OwnerLabel])
			} else {
				fmt.Fprintln(stdout, name)
			}
		}
	case "rm":
		name := args[len(args)-1]
		if _, ok := e.volumes[name]; !ok {
			io.WriteString(stderr, "Error: No such volume: "+name+"\n")
			return 1, nil
		}
		delete(e.volumes, name)
	default:
		return 1, errors.New("engine: unknown volume command")
	}
	return 0, nil
}

func (e *engine) empty() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.containers) == 0 && len(e.networks) == 0 && len(e.volumes) == 0
}

func (e *engine) left() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fmt.Sprintf("containers %v networks %v volumes %v", slices.Sorted(maps.Keys(e.containers)), slices.Sorted(maps.Keys(e.networks)), slices.Sorted(maps.Keys(e.volumes)))
}

func fastServicePolls(t *testing.T) {
	t.Helper()
	old := servicePoll
	servicePoll = time.Millisecond
	t.Cleanup(func() { servicePoll = old })
}

// svcConfig is an environment of a database, which a healthcheck gates, a worker that waits for
// the database to be healthy and a cache the worker only waits to have started.
func svcConfig() ServiceEnvConfig {
	img := func(n string) string { return "sha256:" + strings.Repeat(string(rune('a'+len(n)%6)), 64) }
	return ServiceEnvConfig{
		Place: "aw-place",
		Services: []workspace.Service{
			{Name: "worker", Image: "w:1", DependsOn: []workspace.ServiceDependency{{Name: "db", Condition: workspace.ServiceHealthy}, {Name: "cache", Condition: workspace.ServiceStarted}}},
			{Name: "db", Image: "postgres:alpine", Healthcheck: &workspace.ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "true"}},
				Volumes: []workspace.ServiceVolume{{Name: "data", Target: "/data"}}, Expose: []int{5432}, Environment: map[string]string{"PW": "s3cret"}},
			{Name: "cache", Image: "redis:7"},
		},
		ImageIDs: map[string]string{"worker": img("worker"), "db": img("db"), "cache": img("cache")},
		Runtime:  RuntimeRunc, Default: Limits{CPUs: 1, MemoryBytes: 1 << 29, PIDs: 128},
		ReadyWithin: 5 * time.Second, Labels: map[string]string{"dax.place": "p1"},
	}
}

func svcOpts(t *testing.T, e *engine) []Option {
	return []Option{WithDocker(e), WithLockDir(t.TempDir())}
}

func TestStartServicesOrdersAndWaits(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	e.healthy["aw-place-svc-db"] = 3
	env, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err != nil {
		t.Fatal(err)
	}
	// db and cache are started before the worker, which waits for db to be healthy.
	if got := e.order; len(got) != 3 || got[2] != "aw-place-svc-worker" {
		t.Errorf("run order = %v", got)
	}
	st, err := env.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st {
		if s.State != workspace.ServiceStateReady || s.Starts != 1 || s.Address != s.Name {
			t.Errorf("status %+v", s)
		}
	}
	if st[1].Name != "db" || strings.ContainsAny(st[1].Health, "\x1b\x00") || !strings.Contains(st[1].Health, "not ready") {
		t.Errorf("db status %+v", st[1])
	}
	if !slices.Equal(st[1].Dependents, []string{"worker"}) {
		t.Errorf("dependents = %v", st[1].Dependents)
	}
	// The worker was run only after db reported healthy: its run is after db's third inspect.
	var worker, lastDBInspect int
	for i, c := range e.calls {
		if strings.HasPrefix(c, "run ") && strings.Contains(c, "--name aw-place-svc-worker") {
			worker = i
		}
		if strings.HasPrefix(c, "inspect ") && strings.HasSuffix(c, "aw-place-svc-db") && i < worker || (strings.HasPrefix(c, "inspect ") && strings.HasSuffix(c, "aw-place-svc-db") && worker == 0) {
			lastDBInspect = i
		}
	}
	if worker == 0 || lastDBInspect == 0 || lastDBInspect > worker {
		t.Errorf("worker run at %d, last db inspect before it at %d", worker, lastDBInspect)
	}
	// The secret is in the docker environment of the run, never in an argument.
	for i, c := range e.calls {
		if strings.Contains(c, "s3cret") {
			t.Errorf("a value in call %q", c)
		}
		if strings.Contains(c, "--name aw-place-svc-db") && !slices.Equal(e.envs[i], []string{"PW=s3cret"}) {
			t.Errorf("env of the run = %q", e.envs[i])
		}
	}
	if err := env.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !e.empty() {
		t.Errorf("left after Close: %s", e.left())
	}
}

func TestStartServicesFailureTearsDownEverything(t *testing.T) {
	fastServicePolls(t)
	for name, setup := range map[string]func(*engine){
		"a run that fails": func(e *engine) {
			e.failRun["aw-place-svc-worker"] = "Error response from daemon: pull access denied for w"
		},
		"a service that exits": func(e *engine) { e.exitOnRun["aw-place-svc-db"] = 3 },
		"never healthy":        func(e *engine) { e.unhealthy["aw-place-svc-db"] = true },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEngine()
			setup(e)
			cfg := svcConfig()
			cfg.ReadyWithin = 300 * time.Millisecond
			_, err := StartServices(context.Background(), cfg, svcOpts(t, e)...)
			if err == nil {
				t.Fatal("no error")
			}
			t.Log(err)
			msg := err.Error()
			if !strings.Contains(msg, "worker") && !strings.Contains(msg, "db") {
				t.Errorf("error names no service: %v", err)
			}
			if !e.empty() {
				t.Errorf("left after a failed start: %s", e.left())
			}
		})
	}
	// An ended service says its exit code and the end of its output, cleaned.
	e := newEngine()
	e.exitOnRun["aw-place-svc-db"] = 3
	_, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err == nil || !strings.Contains(err.Error(), "exit 3") || !strings.Contains(err.Error(), "boom: could not open file") {
		t.Errorf("err = %v", err)
	}
}

func TestStartServicesRefusesAnotherOwnersLeftovers(t *testing.T) {
	e := newEngine()
	e.networks["aw-place-svc"] = map[string]string{label: "1", OwnerLabel: "someone-else"}
	_, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err == nil {
		t.Fatal("no error")
	}
	if _, ok := e.networks["aw-place-svc"]; !ok {
		t.Error("another owner's network was removed")
	}
	if len(e.order) != 0 {
		t.Errorf("services were run: %v", e.order)
	}
}

func TestServiceLogsAndRestart(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	opts := svcOpts(t, e)
	env, err := StartServices(context.Background(), svcConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	e.mu.Lock()
	e.containers["aw-place-svc-cache"].logs = "2026-12-19T10:00:01.000000000Z hello\x1b[31m red\x00\n2026-12-19T10:00:02.000000000Z second\n"
	e.mu.Unlock()
	l, err := env.Logs(ctx, "cache", workspace.ServiceLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(l.Text, "\x1b\x00") || !strings.Contains(l.Text, "hello") || l.Next != "2026-12-19T10:00:02.000000000Z" {
		t.Errorf("log = %+v", l)
	}
	l, err = env.Logs(ctx, "cache", workspace.ServiceLogOptions{Since: l.Next})
	if err != nil || l.Text != "" {
		t.Errorf("a read after the cursor = %+v, %v", l, err)
	}
	if _, err := env.Logs(ctx, "nope", workspace.ServiceLogOptions{}); !errors.Is(err, workspace.ErrNoService) {
		t.Errorf("unknown service: %v", err)
	}
	st, err := env.Restart(ctx, "cache")
	if err != nil || st.Starts != 2 || st.State != workspace.ServiceStateReady {
		t.Errorf("restart = %+v, %v", st, err)
	}
	// An ended service is started, not restarted.
	e.mu.Lock()
	e.containers["aw-place-svc-cache"].running = false
	e.containers["aw-place-svc-cache"].exit = 1
	e.mu.Unlock()
	if st, _ = env.state(ctx, "cache"); st.State != workspace.ServiceStateEnded || st.ExitCode == nil || *st.ExitCode != 1 {
		t.Errorf("state = %+v", st)
	}
	if st, err = env.Restart(ctx, "cache"); err != nil || st.Starts != 3 {
		t.Errorf("restart = %+v, %v", st, err)
	}
	// A service that is starting is not restarted.
	e.mu.Lock()
	db := e.containers["aw-place-svc-db"]
	db.health, db.inspects = "starting", 0
	e.healthy["aw-place-svc-db"] = 1 << 30
	e.mu.Unlock()
	if _, err := env.Restart(ctx, "db"); !errors.Is(err, workspace.ErrServiceStarting) {
		t.Errorf("restart of a starting service: %v", err)
	}
	e.mu.Lock()
	e.healthy["aw-place-svc-db"] = 0
	e.mu.Unlock()
	// Restart removes the container and its own volume and makes both again.
	before := e.containers["aw-place-svc-db"].id
	e.mu.Lock()
	n := len(e.calls)
	e.mu.Unlock()
	st, err = env.Restart(ctx, "db")
	if err != nil || st.State != workspace.ServiceStateReady || st.Starts != 2 {
		t.Fatalf("restart = %+v, %v", st, err)
	}
	if e.containers["aw-place-svc-db"].id == before {
		t.Error("the container was kept")
	}
	got := strings.Join(e.calls[n:], "\n")
	if !strings.Contains(got, "volume rm -f aw-place-vol-data") || !strings.Contains(got, "volume create") {
		t.Errorf("restart calls:\n%s", got)
	}
	if err := env.Close(ctx); err != nil || !e.empty() {
		t.Errorf("close = %v, left %s", err, e.left())
	}
}

func TestRestartLeavesASharedVolumeAsItIs(t *testing.T) {
	fastServicePolls(t)
	cfg := svcConfig()
	cfg.Services[2].Volumes = []workspace.ServiceVolume{{Name: "data", Target: "/x"}}
	e := newEngine()
	env, err := StartServices(context.Background(), cfg, svcOpts(t, e)...)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close(context.Background())
	before := e.containers["aw-place-svc-db"].id
	e.mu.Lock()
	n := len(e.calls)
	e.mu.Unlock()
	st, err := env.Restart(context.Background(), "db")
	if err != nil || st.State != workspace.ServiceStateReady || st.Starts != 2 {
		t.Fatalf("restart = %+v, %v", st, err)
	}
	if len(e.containers) != 3 || e.containers["aw-place-svc-db"].id == before {
		t.Errorf("after the restart: %s", e.left())
	}
	if got := strings.Join(e.calls[n:], "\n"); strings.Contains(got, "volume rm") || strings.Contains(got, "volume create") {
		t.Errorf("the shared volume was touched:\n%s", got)
	}
}

func TestRemoveSweepAndCloseTakeTheServices(t *testing.T) {
	fastServicePolls(t)
	// A place container carries the services label; Sweep, Remove and Close end its services.
	seed := func(t *testing.T) (*engine, []Option, string) {
		e := newEngine()
		dir := t.TempDir()
		opts := []Option{WithDocker(e), WithLockDir(dir)}
		env, err := StartServices(context.Background(), svcConfig(), opts...)
		if err != nil {
			t.Fatal(err)
		}
		_ = env
		_, owner, err := newOptions(opts).scope()
		if err != nil {
			t.Fatal(err)
		}
		e.containers["aw-place"] = &engContainer{id: "p" + strings.Repeat("0", 63), name: "aw-place", running: true, labels: map[string]string{
			label: "1", OwnerLabel: owner, serviceNetworkLabel: "1", "dax.place": "p1"}}
		return e, opts, dir
	}
	t.Run("Remove", func(t *testing.T) {
		e, opts, _ := seed(t)
		if err := Remove(context.Background(), "aw-place", opts...); err != nil {
			t.Fatal(err)
		}
		if !e.empty() {
			t.Errorf("left: %s", e.left())
		}
	})
	t.Run("Sweep", func(t *testing.T) {
		e, opts, dir := seed(t)
		if err := os.WriteFile(lockPath(dir, "aw-place"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		removed, err := Sweep(context.Background(), map[string]string{"dax.place": "p1"}, nil, opts...)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(removed, []string{"aw-place"}) || !e.empty() {
			t.Errorf("removed %v, left: %s", removed, e.left())
		}
	})
	t.Run("an orphan", func(t *testing.T) {
		e, opts, dir := seed(t)
		delete(e.containers, "aw-place") // the place is gone, its services are not
		if err := os.WriteFile(lockPath(dir, "aw-place"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// A sweep of other labels leaves them; the same labels clear them.
		if _, err := Sweep(context.Background(), map[string]string{"dax.place": "other"}, nil, opts...); err != nil {
			t.Fatal(err)
		}
		if e.empty() {
			t.Fatal("swept by labels it does not carry")
		}
		if _, err := Sweep(context.Background(), map[string]string{"dax.place": "p1"}, nil, opts...); err != nil {
			t.Fatal(err)
		}
		if !e.empty() {
			t.Errorf("left: %s", e.left())
		}
	})
	t.Run("an orphan whose lock is held", func(t *testing.T) {
		e, opts, dir := seed(t)
		delete(e.containers, "aw-place")
		f, err := tryLock(lockPath(dir, "aw-place"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock(f)
		if _, err := SweepServices(context.Background(), opts...); err != nil {
			t.Fatal(err)
		}
		if e.empty() {
			t.Error("swept the services of a place whose lock is held")
		}
	})
	t.Run("an orphan with no lock file", func(t *testing.T) {
		e, opts, _ := seed(t)
		delete(e.containers, "aw-place")
		if _, err := SweepServices(context.Background(), append(opts, WithServiceOrphanAge(1<<62))...); err != nil {
			t.Fatal(err)
		}
		if e.empty() {
			t.Error("swept the services of a place that has no lock file, which a make under way has")
		}
		// Older than the age rule, they go.
		if _, err := SweepServices(context.Background(), append(opts, WithServiceOrphanAge(time.Hour))...); err != nil {
			t.Fatal(err)
		}
		if !e.empty() {
			t.Errorf("left: %s", e.left())
		}
	})
}

func TestAPlaceWithServicesEndsThemWithItself(t *testing.T) {
	fastPolls(t)
	f := &fakeDocker{rules: startRules()}
	dir, opts := testOpts(t, f)
	_ = dir
	cfg := testConfig()
	cfg.ServiceNetwork, cfg.ServiceNames = true, []string{"db"}
	c, err := New(context.Background(), cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	runs := f.callsWith("run ")
	if len(runs) != 1 || !strings.Contains(runs[0], "--network aw-test-svc") || !strings.Contains(runs[0], "--label "+serviceNetworkLabel+"=1") {
		t.Errorf("run = %q", runs)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.callsWith("ps -a --no-trunc --filter label=" + servicePlaceLabel + "=aw-test"); len(got) != 1 {
		t.Errorf("Close did not look for the services: %q", f.calls)
	}
	if got := f.callsWith("network ls"); len(got) == 0 {
		t.Error("Close did not look for the network")
	}
}

func TestStartServicesRefusesNamesOverTheLimit(t *testing.T) {
	e := newEngine()
	cfg := svcConfig()
	cfg.Place = "aw-" + strings.Repeat("p", 60)
	_, err := StartServices(context.Background(), cfg, svcOpts(t, e)...)
	if err == nil || !strings.Contains(err.Error(), "over 63") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls) != 0 {
		t.Errorf("docker was called: %q", e.calls)
	}
	cfg.Place = "aw-place"
	cfg.Services[1].Name = "db-" + strings.Repeat("x", 50)
	cfg.Services[0].DependsOn[0].Name = cfg.Services[1].Name
	_, err = StartServices(context.Background(), cfg, svcOpts(t, e)...)
	if err == nil || !strings.Contains(err.Error(), cfg.Services[1].Name) {
		t.Fatalf("err = %v", err)
	}
}

func TestRestartStartsTheServiceEmpty(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	env, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close(context.Background())
	// The other services are not restarted.
	ids := map[string]string{}
	for n, c := range e.containers {
		ids[n] = c.id
	}
	if _, err := env.Restart(context.Background(), "db"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"aw-place-svc-cache", "aw-place-svc-worker"} {
		if e.containers[other].id != ids[other] {
			t.Errorf("%s was restarted", other)
		}
	}
	if e.containers["aw-place-svc-db"].id == ids["aw-place-svc-db"] {
		t.Error("db kept its container")
	}
}

func TestAServiceOfAnotherPlaceOrVolumeIsNotTouched(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	env, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close(context.Background())
	ctx := context.Background()
	// A container under the service's name that belongs to another place: not read, not removed.
	e.mu.Lock()
	e.containers["aw-place-svc-cache"].labels[servicePlaceLabel] = "other"
	e.mu.Unlock()
	if _, err := env.state(ctx, "cache"); err == nil {
		t.Error("the state of another place's container was read")
	}
	if _, err := env.Logs(ctx, "cache", workspace.ServiceLogOptions{}); err == nil {
		t.Error("the logs of another place's container were read")
	}
	if _, err := env.Restart(ctx, "cache"); err == nil || e.containers["aw-place-svc-cache"] == nil {
		t.Errorf("restart = %v, and the container is %v", err, e.containers["aw-place-svc-cache"])
	}
	e.mu.Lock()
	e.containers["aw-place-svc-cache"].labels[servicePlaceLabel] = "aw-place"
	// A volume under the name that belongs to another place is kept.
	e.volumes["aw-place-vol-data"][servicePlaceLabel] = "other"
	e.mu.Unlock()
	if _, err := env.Restart(ctx, "db"); err == nil || !strings.Contains(err.Error(), "not of the place") || e.volumes["aw-place-vol-data"] == nil {
		t.Errorf("restart with another place's volume = %v", err)
	}
	e.mu.Lock()
	e.volumes["aw-place-vol-data"][servicePlaceLabel] = "aw-place"
	e.mu.Unlock()
}

func TestAServiceEnvironmentIsRefusedForItsNamesAndWait(t *testing.T) {
	e := newEngine()
	for _, place := range []string{"aw-svc", "aw-svc-x", "aw-vol-x"} {
		cfg := svcConfig()
		cfg.Place = place
		if _, err := StartServices(context.Background(), cfg, svcOpts(t, e)...); err == nil {
			t.Errorf("place %q was accepted", place)
		}
	}
	cfg := svcConfig()
	cfg.ReadyWithin = MaxServiceReadyWithin + time.Second
	if _, err := StartServices(context.Background(), cfg, svcOpts(t, e)...); err == nil || !strings.Contains(err.Error(), "ReadyWithin") {
		t.Errorf("a wait over the bound: %v", err)
	}
	if len(e.calls) != 0 {
		t.Errorf("docker was called: %v", e.calls)
	}
}

func TestANetworkThatIsNotInternalIsRefused(t *testing.T) {
	e := newEngine()
	e.openNetworks = true
	_, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err == nil || !strings.Contains(err.Error(), "not internal") {
		t.Fatalf("err = %v", err)
	}
	if !e.empty() {
		t.Errorf("left: %s", e.left())
	}
}

func TestAVanishedContainerSaysSo(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	env, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e)...)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close(context.Background())
	e.mu.Lock()
	delete(e.containers, "aw-place-svc-cache")
	e.mu.Unlock()
	st, err := env.state(context.Background(), "cache")
	if err != nil || st.State != workspace.ServiceStateFailed || st.Health != "container is gone" {
		t.Errorf("state = %+v, %v", st, err)
	}
}

func TestCleanTextReplacesBidirectionalControls(t *testing.T) {
	in := "a\u202ebc\u2066d\u2069e\u200ef\u200fg\u202ah\nok\t"
	if got, want := cleanText(in), "a?bc?d?e?f?g?h\nok\t"; got != want {
		t.Errorf("cleanText = %q, want %q", got, want)
	}
}

func TestNotReadyIsAServiceErrorWithItsOutput(t *testing.T) {
	fastServicePolls(t)
	e := newEngine()
	e.unhealthy["aw-place-svc-db"] = true
	cfg := svcConfig()
	cfg.ReadyWithin = 300 * time.Millisecond
	_, err := StartServices(context.Background(), cfg, svcOpts(t, e)...)
	var se *workspace.ServiceError
	if !errors.As(err, &se) || se.Kind != workspace.ServiceNotReady || se.Service != "db" || se.State != workspace.ServiceStateUnhealthy {
		t.Fatalf("err = %v (%+v)", err, se)
	}
	// The output is cleaned and clipped, and comes last in the text.
	e2 := newEngine()
	env, err := StartServices(context.Background(), svcConfig(), svcOpts(t, e2)...)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close(context.Background())
	e2.mu.Lock()
	e2.containers["aw-place-svc-cache"].logs = "2026-12-19T10:00:01.000000000Z boom\x1b[31m " + strings.Repeat("x", 5000) + "\u202e\n"
	e2.mu.Unlock()
	err = env.notReady(context.Background(), workspace.ServiceStatus{Name: "cache", State: workspace.ServiceStateEnded})
	if !errors.As(err, &se) || se.Kind != workspace.ServiceNotReady || se.State != workspace.ServiceStateEnded ||
		se.Output == "" || len(se.Output) > healthClip+4 || strings.ContainsAny(se.Output, "\x1b\u202e") || !strings.Contains(err.Error(), "its output ends: ") {
		t.Errorf("err = %v, output %q", err, se.Output)
	}
}
