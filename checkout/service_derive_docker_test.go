//go:build docker

package checkout

// Docker tests of the services of derived places and of plan runs. Same needs as
// service_docker_test.go: AGENTWORKSPACE_CHECKOUT_IMAGE (sh, git, nc, wget) for the place and
// busybox:latest for the services.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// dataWeb is a busybox service that serves /data/www on 8080 from a named volume, so a test
// can write a marker into one instance and look for it in another.
func dataWeb() agentworkspace.Service {
	s := webService()
	s.Command = []string{"sh", "-c", "mkdir -p /data/www && echo hello-from-service > /data/www/index.html && exec httpd -f -p 8080 -h /data/www"}
	s.Volumes = []agentworkspace.ServiceVolume{{Name: "data", Target: "/data"}}
	return s
}

// dockerExists reports whether docker knows the object (a container, a network or a volume).
func dockerExists(t *testing.T, kind, name string) bool {
	t.Helper()
	args := []string{kind, "inspect", name}
	if kind == "container" {
		args = []string{"inspect", "--type", "container", name}
	}
	_, code := dockerOut(t, args...)
	return code == 0
}

// serviceNetworkOf is the name of the network the container name is on.
func serviceNetworkOf(t *testing.T, name string) string {
	t.Helper()
	out, code := dockerOut(t, "inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", name)
	if code != 0 {
		t.Fatalf("inspect %s: %s", name, out)
	}
	return strings.TrimSpace(out)
}

func TestDockerDerivedPlaceHasItsOwnServices(t *testing.T) {
	p := svcPlace(t, 60*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{dataWeb()}, nil)
	if out, code := p.inService(t, "web", "echo parent-marker > /data/www/marker"); code != 0 {
		t.Fatalf("the marker: %d %q", code, out)
	}
	if out, code := p.inPlace(t, "wget -q -T 3 -O- http://web:8080/marker"); code != 0 || !strings.Contains(out, "parent-marker") {
		t.Fatalf("the parent sees its marker: %d %q", code, out)
	}

	var child *container.Container
	madeContainer = func(c *container.Container) { child = c }
	made, err := p.m.Derive(p.ctx, p.id, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	childName := placePrefix + made.ID
	t.Cleanup(func() {
		ctx := context.WithoutCancel(p.ctx)
		p.m.Abandon(ctx, made.ID)
		container.RemoveServices(ctx, childName, container.WithLockDir(p.lock))
	})
	if child == nil {
		t.Fatal("Derive did not hand over the derived container")
	}
	inChild := func(script string) (string, int) {
		t.Helper()
		o, e, code, err := child.Exec(p.ctx, []string{"sh", "-c", script}, nil, "", nil)
		if err != nil {
			t.Fatalf("exec %q: %v", script, err)
		}
		return strings.TrimSpace(string(o) + string(e)), code
	}
	// The child reaches its own web by name, and does not see the parent's marker.
	if out, code := inChild("wget -q -T 3 -O- http://web:8080/"); code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Errorf("the child's wget of web: %d %q", code, out)
	}
	if out, code := inChild("wget -q -T 3 -O- http://web:8080/marker"); code == 0 {
		t.Errorf("the child sees the parent's marker: %q", out)
	}
	if len(made.Place.Services) != 1 || made.Place.Services[0].State != agentworkspace.ServiceStateReady {
		t.Errorf("the statement's services = %+v", made.Place.Services)
	}
	// Different containers, on different networks.
	parentWeb, childWeb := container.ServiceContainerName(p.name, "web"), container.ServiceContainerName(childName, "web")
	pn, cn := serviceNetworkOf(t, parentWeb), serviceNetworkOf(t, childWeb)
	if pn != p.name+"-svc" || cn != childName+"-svc" || pn == cn {
		t.Errorf("service networks: parent %q, child %q", pn, cn)
	}
	// The child cannot reach the parent's service container by address.
	ip, code := dockerOut(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", parentWeb)
	if code != 0 || ip == "" {
		t.Fatalf("the parent's service address: %d %q", code, ip)
	}
	if out, code := inChild("timeout 3 nc -z -w 3 " + ip + " 8080"); code == 0 {
		t.Errorf("the child reached the parent's service at %s: %q", ip, out)
	}
	// Dropping the child removes its services and leaves the parent's ready.
	if _, err := p.m.Drop(p.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if dockerExists(t, "container", childWeb) || dockerExists(t, "network", childName+"-svc") {
		t.Error("the child's services are left after Drop")
	}
	if st := p.status(t, "web"); st.State != agentworkspace.ServiceStateReady || st.Starts != 1 {
		t.Errorf("the parent's web = %+v", st)
	}
	if out, code := p.inPlace(t, "wget -q -T 3 -O- http://web:8080/marker"); code != 0 || !strings.Contains(out, "parent-marker") {
		t.Errorf("the parent's marker after Drop: %d %q", code, out)
	}
}

func TestDockerPlanRunUsesItsOwnServices(t *testing.T) {
	p := svcPlace(t, 60*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{dataWeb()}, nil)
	if out, code := p.inService(t, "web", "echo parent-marker > /data/www/marker"); code != 0 {
		t.Fatalf("the marker: %d %q", code, out)
	}
	script := "wget -q -T 3 -O- http://web:8080/ && ( wget -q -T 3 -O- http://web:8080/marker && echo MARKER-SEEN || echo no-marker )"
	plan := agentworkspace.Plan{
		Run:      []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", script}}},
		Services: []string{"web"},
	}
	res, err := p.m.Run(p.ctx, p.id, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 1 || res.Run.Commands[0].Exit != 0 {
		t.Fatalf("run = %+v", res.Run.Commands)
	}
	out, err := os.ReadFile(res.Run.Commands[0].Output)
	if err != nil || !strings.Contains(string(out), "hello-from-service") || !strings.Contains(string(out), "no-marker") || strings.Contains(string(out), "MARKER-SEEN") {
		t.Errorf("run output = %q, %v", out, err)
	}
	if len(res.Services) != 1 || res.Services[0].Name != "web" || res.Services[0].State != agentworkspace.ServiceStateReady {
		t.Errorf("RunResult.Services = %+v", res.Services)
	}
	// Nothing of the run remains.
	for _, args := range [][]string{
		{"ps", "-a", "--format", "{{.Names}}"}, {"network", "ls", "--format", "{{.Name}}"}, {"volume", "ls", "-q"},
	} {
		listed, code := dockerOut(t, args...)
		if code != 0 {
			t.Fatalf("docker %v: %s", args, listed)
		}
		for _, n := range strings.Fields(listed) {
			if strings.HasPrefix(n, placePrefix) && (strings.Contains(n, "-r-svc") || strings.Contains(n, "-r-vol-")) {
				t.Errorf("docker %v still lists %s", args, n)
			}
		}
	}
	// The place's own service is untouched.
	if st := p.status(t, "web"); st.State != agentworkspace.ServiceStateReady || st.Starts != 1 {
		t.Errorf("the place's web = %+v", st)
	}
	if out, code := p.inPlace(t, "wget -q -T 3 -O- http://web:8080/marker"); code != 0 || !strings.Contains(out, "parent-marker") {
		t.Errorf("the place's marker: %d %q", code, out)
	}
	// A plan that names no service has no network: web does not resolve.
	plain := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{{Argv: []string{"sh", "-c", "wget -q -T 3 -O- http://web:8080/"}}}}
	res, err = p.m.Run(p.ctx, p.id, plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 1 || res.Run.Commands[0].Exit == 0 {
		t.Errorf("a run without services reached web: %+v", res.Run.Commands)
	}
}

// TestDockerRestAndReopenRestartsServices rests a derived place with services and reopens it: the
// child's services are gone while it rests, the parent's are untouched, and they are fresh again
// after the reopen, counted as a second start.
func TestDockerRestAndReopenRestartsServices(t *testing.T) {
	p := svcPlace(t, 60*time.Second, 0, nil)
	makeWithServices(t, p, []agentworkspace.Service{webService()}, nil)
	madeContainer = func(*container.Container) {}
	made, err := p.m.Derive(p.ctx, p.id, agentworkspace.DeriveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	childName := placePrefix + made.ID
	t.Cleanup(func() {
		ctx := context.WithoutCancel(p.ctx)
		p.m.Abandon(ctx, made.ID)
		container.RemoveServices(ctx, childName, container.WithLockDir(p.lock))
	})
	// The child's container keeps its name across a rest, so docker exec reaches it before and after.
	inChild := func(script string) (string, int) {
		t.Helper()
		return dockerOut(t, "exec", childName, "sh", "-c", script)
	}
	if out, code := inChild("wget -q -T 3 -O- http://web:8080/"); code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Fatalf("the child's wget of web: %d %q", code, out)
	}
	childWeb := container.ServiceContainerName(childName, "web")
	if err := p.m.Rest(p.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if dockerExists(t, "container", childWeb) {
		t.Error("the child's service container remains after Rest")
	}
	if st := p.status(t, "web"); st.State != agentworkspace.ServiceStateReady {
		t.Errorf("the parent's web after the child rested = %+v", st)
	}
	if _, err := p.m.Reopen(p.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if out, code := inChild("wget -q -T 3 -O- http://web:8080/"); code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Errorf("the child's wget of web after Reopen: %d %q", code, out)
	}
	st, err := p.m.Services(p.ctx, made.ID)
	if err != nil || len(st) != 1 || st[0].State != agentworkspace.ServiceStateReady || st[0].Starts != 2 {
		t.Errorf("the child's services after Reopen = %+v, %v", st, err)
	}
	if st := p.status(t, "web"); st.State != agentworkspace.ServiceStateReady || st.Starts != 1 {
		t.Errorf("the parent's web = %+v", st)
	}
	// Its holder dies with no Rest, its service running: Reopen replaces it.
	orphan(t, p.m, made.ID)
	if _, err := p.m.Reopen(p.ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if out, code := inChild("wget -q -T 3 -O- http://web:8080/"); code != 0 || !strings.Contains(out, "hello-from-service") {
		t.Errorf("the child's wget of web after reopening the orphan: %d %q", code, out)
	}
	st, err = p.m.Services(p.ctx, made.ID)
	if err != nil || len(st) != 1 || st[0].Starts != 3 {
		t.Errorf("the child's services after reopening the orphan = %+v, %v", st, err)
	}
}
