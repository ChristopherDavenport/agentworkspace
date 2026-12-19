//go:build docker

package checkout

// Docker tests of a place's services. They need the image AGENTWORKSPACE_CHECKOUT_IMAGE
// (sh, git, nc from netcat-openbsd, wget) for the place, and busybox:latest on the host
// for the services; a maker never pulls. The runtime is AGENTWORKSPACE_CHECKOUT_RUNTIME
// (runsc when unset), as the other docker tests choose it.

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

const svcBusybox = "busybox:latest"

// svcProbe is the longest a connection attempt of a test may take.
const svcProbe = 3 * time.Second

// svcPlace is a realPlace whose maker allows services from busybox and the place's image.
func svcPlace(t *testing.T, readyWithin time.Duration, volumeBytes int64, change func(*DockerOptions)) *realPlace {
	t.Helper()
	return newRealPlace(t, func(o *DockerOptions) {
		o.Services = ServiceOptions{
			Caps:        agentworkspace.ServiceCaps{Images: []string{svcBusybox, os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")}},
			ReadyWithin: readyWithin, VolumeBytes: volumeBytes,
		}
		if change != nil {
			change(o)
		}
	})
}

// makeWithServices makes the place with the services, and registers a cleanup that
// abandons it and then removes whatever of its services docker still holds, so a failed
// run leaves nothing. It runs before realPlace's own cleanup, which closes the container.
func makeWithServices(t *testing.T, p *realPlace, svcs []agentworkspace.Service, network *agentworkspace.PlaceNetwork) {
	t.Helper()
	p.make(agentworkspace.MakeRequest{Services: svcs, Network: network})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(p.ctx)
		_ = container.RemoveServices(ctx, p.name, container.WithLockDir(p.lock))
	})
}

// dockerOut runs docker with args, bounded, and returns its combined output and exit code.
func dockerOut(t *testing.T, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	code := 0
	if err != nil {
		code = -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return strings.TrimSpace(string(out)), code
}

// inService runs a shell command in the service's container, bounded.
func (p *realPlace) inService(t *testing.T, svc, script string) (string, int) {
	t.Helper()
	return dockerOut(t, "exec", container.ServiceContainerName(p.name, svc), "sh", "-c", script)
}

// inPlace runs a shell command in the place's container.
func (p *realPlace) inPlace(t *testing.T, script string) (string, int) {
	t.Helper()
	o, e, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", script}, nil, "", nil)
	if err != nil {
		t.Fatalf("exec %q: %v", script, err)
	}
	return strings.TrimSpace(string(o) + string(e)), code
}

// status reads the service's status through the maker.
func (p *realPlace) status(t *testing.T, name string) agentworkspace.ServiceStatus {
	t.Helper()
	sts, err := p.m.Services(p.ctx, p.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sts {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no service %s in %+v", name, sts)
	return agentworkspace.ServiceStatus{}
}

// recorded is the statement the place's manifest records for Make.
func (p *realPlace) recorded(t *testing.T) agentworkspace.Made {
	t.Helper()
	mf, err := ReadManifest(p.state + "/" + p.id)
	if err != nil || mf.Recorded == nil {
		t.Fatalf("manifest: %+v, %v", mf.Recorded, err)
	}
	return *mf.Recorded
}

// webService is a busybox service that serves a file on 8080 and has a healthcheck.
func webService() agentworkspace.Service {
	return agentworkspace.Service{
		Name: "web", Image: svcBusybox, Expose: []int{8080},
		Command: []string{"sh", "-c", "mkdir -p /tmp/www && echo hello-from-service > /tmp/www/index.html && exec httpd -f -p 8080 -h /tmp/www"},
		Healthcheck: &agentworkspace.ServiceHealthcheck{
			Test:            []string{"/bin/sh", "-c", "wget -q -O- http://127.0.0.1:8080/"},
			IntervalSeconds: 1, TimeoutSeconds: 2, Retries: 20,
		},
	}
}

// sleeper is a busybox service that only runs.
func sleeper(name string, vols ...agentworkspace.ServiceVolume) agentworkspace.Service {
	return agentworkspace.Service{Name: name, Image: svcBusybox, Command: []string{"sleep", "600"}, Volumes: vols}
}

func TestDockerServicesReachByName(t *testing.T) {
	p := svcPlace(t, 90*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{webService()}, nil)

	out, code := p.inPlace(t, "wget -q -T 3 -O- http://web:8080/")
	if code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Errorf("the place's wget of the service: exit %d, output %q", code, out)
	}
	if st := p.status(t, "web"); st.State != agentworkspace.ServiceStateReady || st.Starts != 1 || st.Address != "web" || !slices.Equal(st.Expose, []int{8080}) {
		t.Errorf("status = %+v", st)
	}
	made := p.recorded(t)
	if len(made.Place.Services) != 1 || made.Place.Services[0].Name != "web" || made.Place.Services[0].State != agentworkspace.ServiceStateReady {
		t.Errorf("the statement's services = %+v", made.Place.Services)
	}
	if made.Place.Network == nil || made.Place.Network.Mode != agentworkspace.NetworkInternal {
		t.Errorf("the statement's network = %+v, want internal", made.Place.Network)
	}
}

// connects runs a connection attempt, bounded by svcProbe, in the service's container
// (busybox nc) or the place's (netcat-openbsd nc), and reports whether it connected.
func (p *realPlace) connects(t *testing.T, fromService bool, host, port string) (bool, string) {
	t.Helper()
	if fromService {
		out, code := p.inService(t, "web", "echo | timeout 3 nc -w 3 "+host+" "+port)
		return code == 0, out
	}
	out, code := p.inPlace(t, "timeout 3 nc -z -w 3 "+host+" "+port)
	return code == 0, out
}

func TestDockerServicesHaveNoRouteOut(t *testing.T) {
	p := svcPlace(t, 90*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{webService()}, nil)

	gateway, _ := dockerOut(t, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", container.ServiceNetworkName(p.name))
	docker0, _ := dockerOut(t, "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", "bridge")
	t.Logf("the services network's gateway: %q; the default bridge's: %q", gateway, docker0)
	type target struct{ host, port string }
	targets := []target{{"1.1.1.1", "80"}, {"169.254.169.254", "80"}}
	for _, g := range strings.Fields(gateway) {
		targets = append(targets, target{g, "80"}, target{g, "8080"})
	}
	for _, g := range strings.Fields(docker0) {
		targets = append(targets, target{g, "80"})
	}
	for _, tg := range targets {
		for _, from := range []bool{true, false} {
			ok, why := p.connects(t, from, tg.host, tg.port)
			where := map[bool]string{true: "the service", false: "the place"}[from]
			if ok {
				t.Errorf("%s connected to %s:%s: %s", where, tg.host, tg.port, why)
			}
		}
	}
	// The name lookup: whether docker's embedded DNS forwards from an internal network.
	for _, from := range []bool{true, false} {
		where := map[bool]string{true: "the service", false: "the place"}[from]
		script := "getent hosts example.com; echo getent-exit=$?; nslookup example.com 2>&1; echo nslookup-exit=$?"
		var out string
		var code int
		if from {
			out, code = p.inService(t, "web", script)
		} else {
			out, code = p.inPlace(t, script)
		}
		t.Logf("lookup of example.com from %s (exit %d):\n%s", where, code, out)
		if strings.Contains(out, "getent-exit=0") {
			t.Errorf("%s resolved example.com", where)
		}
	}
}

func TestDockerServicesAllowModeKeepsTheProxyApart(t *testing.T) {
	var proxy *container.ProxySidecar
	p := svcPlace(t, 90*time.Second, 0, func(o *DockerOptions) {
		proxy = &container.ProxySidecar{Binary: egressProxy(t)}
		o.Networks = []string{string(container.NetworkNone), string(container.NetworkAllow)}
		o.PlaceProxy = proxy
	})
	makeWithServices(t, p, []agentworkspace.Service{webService()},
		&agentworkspace.PlaceNetwork{Mode: string(container.NetworkAllow), Hosts: []string{"proxy.golang.org"}})

	if out, _ := p.inPlace(t, "echo $HTTP_PROXY / $NO_PROXY"); !strings.Contains(out, "web") {
		t.Errorf("the place's proxy variables do not bypass the service: %q", out)
	}
	out, code := p.inPlace(t, "wget -q -T 3 -O- http://web:8080/")
	if code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Errorf("the allow place's wget of the service: exit %d, output %q", code, out)
	}
	proxyName := container.Config{Name: p.name}.ProxyName()
	ips, code := dockerOut(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", proxyName)
	if code != 0 || len(strings.Fields(ips)) == 0 {
		t.Fatalf("the proxy sidecar %s has no address: exit %d, %q", proxyName, code, ips)
	}
	for _, ip := range strings.Fields(ips) {
		if ok, why := p.connects(t, true, ip, "3128"); ok {
			t.Errorf("the service reaches the proxy at %s:3128: %s", ip, why)
		}
	}
	// And the sidecar is on no services network.
	nets, _ := dockerOut(t, "inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", proxyName)
	if strings.Contains(nets, container.ServiceNetworkName(p.name)) {
		t.Errorf("the proxy sidecar is on the services network: %s", nets)
	}
}

func TestDockerServiceEndsAndRestarts(t *testing.T) {
	p := svcPlace(t, 90*time.Second, 0, nil)
	job := agentworkspace.Service{
		Name: "job", Image: svcBusybox,
		Command: []string{"sh", "-c", "echo job-started; date > /data/marker; sleep 3; exit 7"},
		Volumes: []agentworkspace.ServiceVolume{{Name: "jobdata", Target: "/data"}},
	}
	keep := sleeper("keep", agentworkspace.ServiceVolume{Name: "keepdata", Target: "/data"})
	makeWithServices(t, p, []agentworkspace.Service{job, keep}, nil)

	waitState := func(name string, want agentworkspace.ServiceState) agentworkspace.ServiceStatus {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			st := p.status(t, name)
			if st.State == want || time.Now().After(deadline) {
				return st
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	st := waitState("job", agentworkspace.ServiceStateEnded)
	if st.State != agentworkspace.ServiceStateEnded || st.ExitCode == nil || *st.ExitCode != 7 {
		t.Errorf("job = %+v, want ended with exit code 7", st)
	}
	st, err := p.m.RestartService(p.ctx, p.id, "job")
	if err != nil || st.Starts != 2 || (st.State != agentworkspace.ServiceStateReady && st.State != agentworkspace.ServiceStateEnded) {
		t.Errorf("restart = %+v, %v", st, err)
	}
	// Output: text, and the byte cap.
	l, err := p.m.ServiceLogs(p.ctx, p.id, "job", agentworkspace.ServiceLogOptions{})
	if err != nil || !strings.Contains(l.Text, "job-started") || l.Next == "" {
		t.Errorf("logs = %+v, %v", l, err)
	}
	l, err = p.m.ServiceLogs(p.ctx, p.id, "job", agentworkspace.ServiceLogOptions{MaxBytes: 5})
	if err != nil || len(l.Text) > 5 || !l.Truncated {
		t.Errorf("capped logs = %+v, %v", l, err)
	}
	// A restart starts the service empty: what it wrote to its named volume and to /tmp is gone.
	if out, code := p.inService(t, "keep", "touch /data/old /tmp/old && ls /data /tmp"); code != 0 {
		t.Fatalf("writing the markers: %d %q", code, out)
	}
	st, err = p.m.RestartService(p.ctx, p.id, "keep")
	if err != nil || st.State != agentworkspace.ServiceStateReady || st.Starts != 2 {
		t.Errorf("restart = %+v, %v", st, err)
	}
	if out, code := p.inService(t, "keep", "test ! -e /data/old && test ! -e /tmp/old && echo gone"); code != 0 || out != "gone" {
		t.Errorf("after the restart a marker is still there: %d %q", code, out)
	}
}

func TestDockerServiceFailureLeavesNothing(t *testing.T) {
	p := svcPlace(t, 10*time.Second, 0, nil)
	bad := sleeper("sick")
	bad.Healthcheck = &agentworkspace.ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "false"}, IntervalSeconds: 1, Retries: 1}
	names := func() string {
		var all []string
		for _, args := range [][]string{
			{"ps", "-a", "--format", "{{.Names}}", "--filter", "name=" + placePrefix},
			{"network", "ls", "--format", "{{.Name}}", "--filter", "name=" + placePrefix},
			{"volume", "ls", "--format", "{{.Name}}", "--filter", "name=" + placePrefix},
		} {
			out, _ := dockerOut(t, args...)
			all = append(all, out)
		}
		return strings.Join(all, "|")
	}
	before := names()
	req := makeRequestFor(p, []agentworkspace.Service{sleeper("good"), bad})
	_, err := p.m.Make(p.ctx, req)
	if err == nil || !strings.Contains(err.Error(), "sick") {
		t.Fatalf("Make err = %v, want one naming the service", err)
	}
	t.Log(err)
	if after := names(); after != before {
		t.Errorf("docker holds, before %q, after %q", before, after)
	}
}

// makeRequestFor is a request over p's repository with services.
func makeRequestFor(p *realPlace, svcs []agentworkspace.Service) agentworkspace.MakeRequest {
	return agentworkspace.MakeRequest{Location: p.repo, Image: p.image, Runtime: p.runtime, Services: svcs}
}

func TestDockerServiceWritesAreBounded(t *testing.T) {
	p := svcPlace(t, 90*time.Second, 8<<20, nil)
	makeWithServices(t, p, []agentworkspace.Service{sleeper("bb", agentworkspace.ServiceVolume{Name: "vol", Target: "/vol"})}, nil)

	if out, code := p.inService(t, "bb", "touch /x"); code == 0 {
		t.Errorf("touch /x succeeded in a read-only root: %q", out)
	}
	for _, c := range []struct{ where, script string }{
		{"the 8 MiB volume", "dd if=/dev/zero of=/vol/big bs=1M count=16 2>&1"},
		{"/tmp, 64 MiB", "dd if=/dev/zero of=/tmp/big bs=1M count=80 2>&1"},
	} {
		out, code := p.inService(t, "bb", c.script)
		if code == 0 || !strings.Contains(out, "No space left") {
			t.Errorf("a write past %s: exit %d, output %q", c.where, code, out)
		}
	}
	if out, code := p.inService(t, "bb", "rm -f /vol/big && dd if=/dev/zero of=/vol/ok bs=1M count=4 2>&1"); code != 0 {
		t.Errorf("a write inside the volume failed: %q", out)
	}
}

func TestDockerReturnRemovesServices(t *testing.T) {
	p := svcPlace(t, 90*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{sleeper("a", agentworkspace.ServiceVolume{Name: "va", Target: "/v"}), sleeper("b")}, nil)
	name := p.name
	held := func() string {
		var all []string
		for _, args := range [][]string{
			{"ps", "-a", "--format", "{{.Names}}", "--filter", "name=" + name},
			{"network", "ls", "--format", "{{.Name}}", "--filter", "name=" + name},
			{"volume", "ls", "--format", "{{.Name}}", "--filter", "name=" + name},
		} {
			out, _ := dockerOut(t, args...)
			all = append(all, out)
		}
		return strings.Join(all, "|")
	}
	if h := held(); !strings.Contains(h, "-svc-a") || !strings.Contains(h, "-svc") || !strings.Contains(h, "-vol-va") {
		t.Fatalf("docker holds %q before the abandon", h)
	}
	if _, err := p.m.Abandon(p.ctx, p.id); err != nil {
		t.Fatal(err)
	}
	p.c = nil // the container is ended; the cleanup has nothing to close
	if h := held(); strings.Trim(h, "|") != "" {
		t.Errorf("docker still holds %q after the abandon", h)
	}

	// An orphan: services started with no place. A sweep leaves them while they are
	// younger than the age rule, and removes them past it.
	ctx := p.ctx
	id, err := container.ImageDigest(ctx, container.CLI{}, svcBusybox)
	if err != nil {
		t.Fatal(err)
	}
	opts := []container.Option{container.WithLockDir(p.lock)}
	orphan := "aw-orphan-" + p.id
	env, err := container.StartServices(ctx, container.ServiceEnvConfig{
		Place:    orphan,
		Services: []agentworkspace.Service{sleeper("o")},
		ImageIDs: map[string]string{"o": id},
		Runtime:  container.RuntimeRunc, Default: container.Limits{CPUs: 1, MemoryBytes: 256 << 20, PIDs: 128},
		ReadyWithin: 60 * time.Second,
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Close(context.WithoutCancel(ctx)) })
	if _, err := container.SweepServices(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	if out, _ := dockerOut(t, "ps", "-a", "--format", "{{.Names}}", "--filter", "name="+orphan); out == "" {
		t.Fatal("a young orphan was swept")
	}
	time.Sleep(2 * time.Second)
	if _, err := container.SweepServices(ctx, append(opts, container.WithServiceOrphanAge(time.Second))...); err != nil {
		t.Fatal(err)
	}
	if out, _ := dockerOut(t, "ps", "-a", "--format", "{{.Names}}", "--filter", "name="+orphan); out != "" {
		t.Errorf("an old orphan was not swept: %q", out)
	}
	if out, _ := dockerOut(t, "network", "ls", "--format", "{{.Name}}", "--filter", "name="+orphan); out != "" {
		t.Errorf("its network was not swept: %q", out)
	}
}
