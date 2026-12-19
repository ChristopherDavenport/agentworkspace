package container

import (
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const svcImageID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func svcSpec(s workspace.Service) ServiceSpec {
	return ServiceSpec{
		Place: "aw-place", Service: s, ImageID: svcImageID, Runtime: RuntimeRunsc,
		Limits: Limits{CPUs: 1, MemoryBytes: 536870912, PIDs: 256},
		Labels: map[string]string{servicePlaceLabel: "aw-place", "dax.place": "p1"},
	}
}

func TestServiceRunArgsGolden(t *testing.T) {
	s := svcSpec(workspace.Service{
		Name: "db", Image: "postgres:alpine",
		Entrypoint:  []string{"docker-entrypoint.sh", "-x"},
		Command:     []string{"postgres", "-c", "fsync=off"},
		Environment: map[string]string{"POSTGRES_PASSWORD": "hunter2", "A": "b"},
		User:        "70:70", WorkingDir: "/srv",
		Healthcheck: &workspace.ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "pg_isready -U postgres"}, IntervalSeconds: 2, TimeoutSeconds: 1.5, StartPeriodSeconds: 5, Retries: 10},
		Tmpfs:       []string{"/var/cache"},
		Volumes:     []workspace.ServiceVolume{{Name: "data", Target: "/var/lib/postgresql/data"}, {Name: "ro", Target: "/etc/ro", ReadOnly: true}},
	})
	s.ImageVolumes = []string{"/var/lib/postgresql/data", "/other"}
	args, env, err := s.ServiceRunArgs("owner-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"run", "-d", "--init", "--pull", "never", "--name", "aw-place-svc-db",
		"--label", label + "=1", "--label", OwnerLabel + "=owner-1", "--label", serviceLabel + "=db",
		"--label", "dax.place=p1", "--label", servicePlaceLabel + "=aw-place",
		"--runtime", "runsc",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "FOWNER", "--cap-add", "SETGID", "--cap-add", "SETUID",
		"--security-opt", "no-new-privileges", "--read-only", "--restart", "no",
		"--memory", "536870912", "--memory-swap", "536870912", "--cpus", "1",
		"--pids-limit", "256", "--ulimit", "nproc=256:256",
		"--log-driver", "json-file", "--log-opt", "max-size=1m", "--log-opt", "max-file=2",
		"--network", "aw-place-svc", "--network-alias", "db",
		"--user", "70:70", "-w", "/srv",
		"-e", "A", "-e", "POSTGRES_PASSWORD",
		"--mount", "type=volume,src=aw-place-vol-data,dst=/var/lib/postgresql/data,volume-nocopy",
		"--mount", "type=volume,src=aw-place-vol-ro,dst=/etc/ro,volume-nocopy,readonly",
		"--tmpfs", "/var/cache:rw,nosuid,nodev,size=268435456",
		"--tmpfs", "/other:rw,nosuid,nodev,size=268435456",
		"--tmpfs", "/run:rw,nosuid,nodev,size=67108864",
		"--tmpfs", "/tmp:rw,nosuid,nodev,mode=1777,size=67108864",
		"--health-cmd", "pg_isready -U postgres", "--health-interval", "2s", "--health-timeout", "1.5s",
		"--health-start-period", "5s", "--health-retries", "10",
		"--entrypoint", "docker-entrypoint.sh",
		svcImageID, "-x", "postgres", "-c", "fsync=off",
	}
	argvEqual(t, args, want)
	if !slices.Equal(env, []string{"A=b", "POSTGRES_PASSWORD=hunter2"}) {
		t.Errorf("env = %q", env)
	}
	if strings.Contains(strings.Join(args, " "), "hunter2") {
		t.Error("a value is in the arguments")
	}
}

func TestServiceRunArgsMinimal(t *testing.T) {
	s := svcSpec(workspace.Service{Name: "cache", Image: "redis:7"})
	s.Runtime = RuntimeRunc
	args, env, err := s.ServiceRunArgs("o")
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(args, " ")
	for _, want := range []string{"--no-healthcheck", "--runtime runc", "--tmpfs /run:", "--tmpfs /tmp:", svcImageID} {
		if !strings.Contains(j, want) {
			t.Errorf("%q missing from %s", want, j)
		}
	}
	for _, not := range []string{"--user", "-w ", "--entrypoint", "--health-cmd", "--ulimit", "--mount"} {
		if strings.Contains(j, not) {
			t.Errorf("%q in %s", not, j)
		}
	}
	if len(env) != 0 || !strings.HasSuffix(j, svcImageID) {
		t.Errorf("env = %q, args = %s", env, j)
	}
}

func TestServiceRunArgsKata(t *testing.T) {
	s := svcSpec(workspace.Service{Name: "cache", Image: "redis:7"})
	s.Runtime = RuntimeKata
	s.Limits = Limits{CPUs: 1.5, MemoryBytes: 512 << 20, PIDs: 100}
	args, _, err := s.ServiceRunArgs("o")
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(args, " ")
	for _, want := range []string{"default_vcpus=2", "default_memory=512"} {
		if !strings.Contains(j, want) {
			t.Errorf("%q missing from %s", want, j)
		}
	}
	if strings.Contains(j, "--memory") || strings.Contains(j, "--cpus") {
		t.Errorf("kata is given --memory or --cpus: %s", j)
	}
}

func TestServiceHealthArgs(t *testing.T) {
	got := healthArgs(&workspace.ServiceHealthcheck{Test: []string{"pg_isready", "-d", "it's"}})
	argvEqual(t, got, []string{"--health-cmd", `'pg_isready' '-d' 'it'\''s'`})
	argvEqual(t, healthArgs(nil), []string{"--no-healthcheck"})
}

func TestServiceRunArgsRefuse(t *testing.T) {
	cases := map[string]func(*ServiceSpec){
		"a tag, not a content id": func(s *ServiceSpec) { s.ImageID = "postgres:alpine" },
		"a reserved env name":     func(s *ServiceSpec) { s.Service.Environment = map[string]string{"DOCKER_HOST": "x"} },
		"a proc image volume":     func(s *ServiceSpec) { s.ImageVolumes = []string{"/proc/x"} },
		"a relative image volume": func(s *ServiceSpec) { s.ImageVolumes = []string{"data"} },
		"an unclean tmpfs":        func(s *ServiceSpec) { s.Service.Tmpfs = []string{"/a/../b"} },
		"no limits":               func(s *ServiceSpec) { s.Limits = Limits{} },
		"a user that is a flag":   func(s *ServiceSpec) { s.Service.User = "--privileged" },
		"a volume at /proc":       func(s *ServiceSpec) { s.Service.Volumes = []workspace.ServiceVolume{{Name: "d", Target: "/proc/x"}} },
		"a relative volume":       func(s *ServiceSpec) { s.Service.Volumes = []workspace.ServiceVolume{{Name: "d", Target: "data"}} },
		"a volume name with a dot": func(s *ServiceSpec) {
			s.Service.Volumes = []workspace.ServiceVolume{{Name: "d.x", Target: "/data"}}
		},
	}
	for name, mod := range cases {
		s := svcSpec(workspace.Service{Name: "db", Image: "x"})
		mod(&s)
		if _, _, err := s.ServiceRunArgs("o"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestServiceNetworkAndVolumeArgs(t *testing.T) {
	argvEqual(t, ServiceNetworkCreateArgs("aw-place", "o", map[string]string{"k": "v"}), []string{
		"network", "create", "--internal", "--ipv6=false",
		"-o", "com.docker.network.bridge.gateway_mode_ipv4=isolated",
		"--label", label + "=1", "--label", OwnerLabel + "=o", "--label", "k=v", "aw-place-svc",
	})
	argvEqual(t, ServiceVolumeCreateArgs("aw-place", "data", "o", 0, []string{"a", "b"}, nil), []string{
		"volume", "create", "--driver", "local", "--opt", "type=tmpfs", "--opt", "device=tmpfs",
		"--opt", "o=size=268435456,nosuid,nodev",
		"--label", label + "=1", "--label", OwnerLabel + "=o", "--label", serviceLabel + "=a,b", "aw-place-vol-data",
	})
}

func TestPlaceOnTheServicesNetwork(t *testing.T) {
	// none: the place's network is the services'.
	c := typical()
	c.ServiceNetwork, c.ServiceNames = true, []string{"db", "cache"}
	args, err := c.RunArgs()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--network")
	if i < 0 || args[i+1] != "aw-place-svc" {
		t.Errorf("network = %q", args)
	}
	// allow: its own network, the services' by network connect, and the names bypass the proxy.
	a := allowed()
	a.ServiceNetwork, a.ServiceNames = true, []string{"db", "cache"}
	args, err = a.RunArgsVia(proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	i = slices.Index(args, "--network")
	if i < 0 || args[i+1] != "aw-place-net" {
		t.Errorf("network = %q", args)
	}
	j := strings.Join(args, " ")
	for _, want := range []string{"NO_PROXY=localhost,127.0.0.1,db,cache", "no_proxy=localhost,127.0.0.1,db,cache"} {
		if !strings.Contains(j, want) {
			t.Errorf("%q missing", want)
		}
	}
	// Names need the network, and must be host name labels.
	c.ServiceNetwork = false
	if c.Validate() == nil {
		t.Error("ServiceNames without ServiceNetwork")
	}
	c.ServiceNetwork, c.ServiceNames = true, []string{"a,b"}
	if c.Validate() == nil {
		t.Error("a bad service name")
	}
}
