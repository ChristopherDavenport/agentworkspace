package agentworkspace

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// withImages is c with the images it allows.
func withImages(c ServiceCaps, images ...string) ServiceCaps {
	c.Images = images
	return c
}

func okService(name string) Service { return Service{Name: name, Image: "example/" + name + ":1"} }

func TestValidateServicesAcceptsASoundSet(t *testing.T) {
	svcs := []Service{
		{
			Name: "db", Image: "postgres:16", Command: []string{"postgres", "-c", "fsync=off"}, Entrypoint: []string{"docker-entrypoint.sh"},
			Environment: map[string]string{"POSTGRES_PASSWORD": "x", "_A1": ""}, User: "postgres:postgres", WorkingDir: "/var/lib/postgresql",
			Healthcheck: &ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "pg_isready"}, IntervalSeconds: 5, TimeoutSeconds: 3, StartPeriodSeconds: 10, Retries: 5},
			Tmpfs:       []string{"/tmp"}, Volumes: []ServiceVolume{{Name: "pgdata", Target: "/var/lib/postgresql/data"}},
			Limits: MakeLimits{CPUs: 1, MemoryBytes: 1 << 30, PIDs: 100}, Expose: []int{5432},
		},
		{Name: "app", Image: "example/app:1", DependsOn: []ServiceDependency{{Name: "db", Condition: ServiceHealthy}}},
	}
	if err := ValidateServices(svcs, withImages(DefaultServiceCaps(), "postgres:*", "example/app:1")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateServices(nil, ServiceCaps{AnyImage: true}); err != nil {
		t.Fatal(err)
	}
}

func TestValidateServicesRefusals(t *testing.T) {
	healthy := Service{Name: "db", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"true"}}}
	tests := []struct {
		name string
		svcs []Service
		caps ServiceCaps
		want string
	}{
		{"empty name", []Service{{Image: "i"}}, ServiceCaps{AnyImage: true}, "service #0: name"},
		{"upper case", []Service{{Name: "Db", Image: "i"}}, ServiceCaps{AnyImage: true}, "service Db: name"},
		{"leading digit", []Service{{Name: "1db", Image: "i"}}, ServiceCaps{AnyImage: true}, "name"},
		{"underscore", []Service{{Name: "a_b", Image: "i"}}, ServiceCaps{AnyImage: true}, "name"},
		{"too long", []Service{{Name: "a" + strings.Repeat("b", 63), Image: "i"}}, ServiceCaps{AnyImage: true}, "name"},
		{"reserved place", []Service{{Name: "place", Image: "i"}}, ServiceCaps{AnyImage: true}, "environment's own"},
		{"reserved box", []Service{{Name: "box", Image: "i"}}, ServiceCaps{AnyImage: true}, "environment's own"},
		{"reserved proxy", []Service{{Name: "proxy", Image: "i"}}, ServiceCaps{AnyImage: true}, "environment's own"},
		{"reserved localhost", []Service{{Name: "localhost", Image: "i"}}, ServiceCaps{AnyImage: true}, "environment's own"},
		{"duplicate", []Service{okService("a"), okService("a")}, ServiceCaps{AnyImage: true}, "used twice"},
		{"no image", []Service{{Name: "a"}}, ServiceCaps{AnyImage: true}, "service a: image"},
		{"image with a space", []Service{{Name: "a", Image: "x y"}}, ServiceCaps{AnyImage: true}, "service a: image"},
		{"image with a newline", []Service{{Name: "a", Image: "x\ny"}}, ServiceCaps{AnyImage: true}, "service a: image"},
		{"image starts with dash", []Service{{Name: "a", Image: "-x"}}, ServiceCaps{AnyImage: true}, "service a: image"},
		{"env name", []Service{{Name: "a", Image: "i", Environment: map[string]string{"1A": "x"}}}, ServiceCaps{AnyImage: true}, "service a: environment: name"},
		{"env name with dash", []Service{{Name: "a", Image: "i", Environment: map[string]string{"A-B": "x"}}}, ServiceCaps{AnyImage: true}, "environment"},
		{"env name with equals", []Service{{Name: "a", Image: "i", Environment: map[string]string{"A=B": "x"}}}, ServiceCaps{AnyImage: true}, "environment"},
		{"env NUL", []Service{{Name: "a", Image: "i", Environment: map[string]string{"A": "x\x00"}}}, ServiceCaps{AnyImage: true}, "NUL"},
		{"env bytes", []Service{{Name: "a", Image: "i", Environment: map[string]string{"A": strings.Repeat("x", 100)}}}, ServiceCaps{MaxEnvBytes: 50}, "at most 50"},
		{"user", []Service{{Name: "a", Image: "i", User: "a b"}}, ServiceCaps{AnyImage: true}, "service a: user"},
		{"user with three parts", []Service{{Name: "a", Image: "i", User: "a:b:c"}}, ServiceCaps{AnyImage: true}, "user"},
		{"relative workdir", []Service{{Name: "a", Image: "i", WorkingDir: "app"}}, ServiceCaps{AnyImage: true}, "working_dir"},
		{"unclean workdir", []Service{{Name: "a", Image: "i", WorkingDir: "/a/../b"}}, ServiceCaps{AnyImage: true}, "not clean"},
		{"root workdir", []Service{{Name: "a", Image: "i", WorkingDir: "/"}}, ServiceCaps{AnyImage: true}, "the root"},
		{"proc", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/proc"}}}, ServiceCaps{AnyImage: true}, "/proc"},
		{"under sys", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/sys/x"}}}, ServiceCaps{AnyImage: true}, "/sys"},
		{"dev", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "v", Target: "/dev/shm"}}}}, ServiceCaps{AnyImage: true}, "/dev"},
		{"docker sock", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "v", Target: "/var/run/docker.sock"}}}}, ServiceCaps{AnyImage: true}, "docker.sock"},
		{"run docker sock", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/run/docker.sock"}}}, ServiceCaps{AnyImage: true}, "docker.sock"},
		{"procfs lookalike is fine only when not under", []Service{{Name: "a", Image: "i", Tmpfs: []string{"relative"}}}, ServiceCaps{AnyImage: true}, "not absolute"},
		{"tmpfs twice", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/t", "/t"}}}, ServiceCaps{AnyImage: true}, "used twice"},
		{"volume target twice", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "v", Target: "/d"}, {Name: "w", Target: "/d"}}}}, ServiceCaps{AnyImage: true}, "used twice"},
		{"tmpfs and volume on one target", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/d"}, Volumes: []ServiceVolume{{Name: "v", Target: "/d"}}}}, ServiceCaps{AnyImage: true}, "used twice"},
		{"volume name", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "V_", Target: "/d"}}}}, ServiceCaps{AnyImage: true}, "volume name"},
		{"volumes over the cap", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "v", Target: "/a"}, {Name: "w", Target: "/b"}}}}, ServiceCaps{MaxVolumes: 1}, "2 volumes, at most 1"},
		{"too many services", []Service{okService("a"), okService("b")}, ServiceCaps{MaxServices: 1}, "2 services, at most 1"},
		{"unknown dependency", []Service{{Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "ghost"}}}}, ServiceCaps{AnyImage: true}, `"ghost" is not a service`},
		{"self dependency", []Service{{Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "a"}}}}, ServiceCaps{AnyImage: true}, "depends on itself"},
		{"dependency twice", []Service{okService("b"), {Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "b"}, {Name: "b"}}}}, ServiceCaps{AnyImage: true}, "named twice"},
		{"bad condition", []Service{okService("b"), {Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "b", Condition: "service_completed_successfully"}}}}, ServiceCaps{AnyImage: true}, "condition"},
		{"healthy with no healthcheck", []Service{okService("b"), {Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "b", Condition: ServiceHealthy}}}}, ServiceCaps{AnyImage: true}, "no healthcheck"},
		{"healthy with one is fine, but a cycle is not", []Service{
			{Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "b"}}},
			{Name: "b", Image: "i", DependsOn: []ServiceDependency{{Name: "c"}}},
			{Name: "c", Image: "i", DependsOn: []ServiceDependency{{Name: "a"}}},
		}, ServiceCaps{AnyImage: true}, "a -> b -> c -> a"},
		{"empty healthcheck", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{}}}, ServiceCaps{AnyImage: true}, "no test command"},
		{"healthcheck NUL", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"a\x00"}}}}, ServiceCaps{AnyImage: true}, "NUL"},
		{"interval over", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, IntervalSeconds: 301}}}, ServiceCaps{AnyImage: true}, "interval"},
		{"interval under", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, IntervalSeconds: 0.5}}}, ServiceCaps{AnyImage: true}, "interval"},
		{"timeout under", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, TimeoutSeconds: 0.5}}}, ServiceCaps{AnyImage: true}, "timeout"},
		{"timeout over", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, TimeoutSeconds: 121}}}, ServiceCaps{AnyImage: true}, "timeout"},
		{"tmpfs with options", []Service{{Name: "a", Image: "i", Tmpfs: []string{"/t:size=1m"}}}, ServiceCaps{AnyImage: true}, "takes no options"},
		{"volume target with a comma", []Service{{Name: "a", Image: "i", Volumes: []ServiceVolume{{Name: "v", Target: "/a,b"}}}}, ServiceCaps{AnyImage: true}, "takes no options"},
		{"no image list", []Service{{Name: "db", Image: "x"}}, DefaultServiceCaps(), `service db: image "x": not in the program's list of service images`},
		{"other tag", []Service{{Name: "db", Image: "postgres:16"}}, withImages(DefaultServiceCaps(), "postgres:15"), "not in the program's list"},
		{"digest under a wildcard", []Service{{Name: "db", Image: "postgres@sha256:abc"}}, withImages(DefaultServiceCaps(), "postgres:*"), "not in the program's list"},
		{"tag-less under a wildcard", []Service{{Name: "db", Image: "postgres"}}, withImages(DefaultServiceCaps(), "postgres:*"), "not in the program's list"},
		{"another repository under a wildcard", []Service{{Name: "db", Image: "postgres:5432/x:1"}}, withImages(DefaultServiceCaps(), "postgres:*"), "not in the program's list"},
		{"a star elsewhere", []Service{{Name: "db", Image: "postgres:16"}}, withImages(DefaultServiceCaps(), "post*:16", "*"), "not in the program's list"},
		{"cpus total", []Service{{Name: "a", Image: "i", Limits: MakeLimits{CPUs: 2}}, {Name: "b", Image: "i", Limits: MakeLimits{CPUs: 2}}, {Name: "c", Image: "i"}}, withImages(DefaultServiceCaps(), "i"), "cpus add up to 5, at most 4"},
		{"memory total counts the default", []Service{{Name: "a", Image: "i", Limits: MakeLimits{MemoryBytes: 2 << 30}}, {Name: "b", Image: "i", Limits: MakeLimits{MemoryBytes: 2 << 30}}, {Name: "c", Image: "i"}}, withImages(DefaultServiceCaps(), "i"), "memory_bytes add up to"},
		{"pids total", []Service{{Name: "a", Image: "i", Limits: MakeLimits{PIDs: 512}}, {Name: "b", Image: "i", Limits: MakeLimits{PIDs: 512}}, {Name: "c", Image: "i"}}, withImages(DefaultServiceCaps(), "i"), "pids add up to 1280"},
		{"timeout negative", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, TimeoutSeconds: -1}}}, ServiceCaps{AnyImage: true}, "timeout"},
		{"start period over", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, StartPeriodSeconds: 400}}}, ServiceCaps{AnyImage: true}, "start_period"},
		{"retries over", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, Retries: 21}}}, ServiceCaps{AnyImage: true}, "retries"},
		{"retries negative", []Service{{Name: "a", Image: "i", Healthcheck: &ServiceHealthcheck{Test: []string{"t"}, Retries: -1}}}, ServiceCaps{AnyImage: true}, "retries"},
		{"port zero", []Service{{Name: "a", Image: "i", Expose: []int{0}}}, ServiceCaps{AnyImage: true}, "port 0"},
		{"port high", []Service{{Name: "a", Image: "i", Expose: []int{65536}}}, ServiceCaps{AnyImage: true}, "port 65536"},
		{"command NUL", []Service{{Name: "a", Image: "i", Command: []string{"a\x00"}}}, ServiceCaps{AnyImage: true}, "service a: command"},
		{"entrypoint NUL", []Service{{Name: "a", Image: "i", Entrypoint: []string{"a\x00"}}}, ServiceCaps{AnyImage: true}, "service a: entrypoint"},
		{"negative cpus", []Service{{Name: "a", Image: "i", Limits: MakeLimits{CPUs: -1}}}, ServiceCaps{AnyImage: true}, "cpus"},
		{"negative memory", []Service{{Name: "a", Image: "i", Limits: MakeLimits{MemoryBytes: -1}}}, ServiceCaps{AnyImage: true}, "memory_bytes"},
		{"negative pids", []Service{{Name: "a", Image: "i", Limits: MakeLimits{PIDs: -1}}}, ServiceCaps{AnyImage: true}, "pids"},
		{"cpus over", []Service{{Name: "a", Image: "i", Limits: MakeLimits{CPUs: 3}}}, withImages(DefaultServiceCaps(), "i"), "cpus 3 is over"},
		{"memory over", []Service{{Name: "a", Image: "i", Limits: MakeLimits{MemoryBytes: 3 << 30}}}, withImages(DefaultServiceCaps(), "i"), "memory_bytes"},
		{"pids over", []Service{{Name: "a", Image: "i", Limits: MakeLimits{PIDs: 1000}}}, withImages(DefaultServiceCaps(), "i"), "pids 1000 is over"},
		{"healthcheck on the one depended on", []Service{healthy, {Name: "a", Image: "i", DependsOn: []ServiceDependency{{Name: "db", Condition: "later"}}}}, ServiceCaps{AnyImage: true}, "condition"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateServices(tc.svcs, tc.caps)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

func TestValidateServicesReportsEveryProblem(t *testing.T) {
	svcs := []Service{
		{Name: "Bad", Image: ""},
		{Name: "a", Image: "i", WorkingDir: "rel", Expose: []int{0}, Environment: map[string]string{"1": "x"}},
	}
	err := ValidateServices(svcs, ServiceCaps{AnyImage: true})
	if err == nil {
		t.Fatal("no error")
	}
	if n := len(err.(interface{ Unwrap() []error }).Unwrap()); n != 5 {
		t.Errorf("%d problems, want 5: %v", n, err)
	}
	for _, want := range []string{"service Bad: name", "service Bad: image", "service a: working_dir", "service a: expose", "service a: environment"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestServiceOrderGivesSortedLevels(t *testing.T) {
	dep := func(names ...string) []ServiceDependency {
		var d []ServiceDependency
		for _, n := range names {
			d = append(d, ServiceDependency{Name: n})
		}
		return d
	}
	svcs := []Service{
		{Name: "web", Image: "i", DependsOn: dep("api", "cache")},
		{Name: "api", Image: "i", DependsOn: dep("db")},
		{Name: "cache", Image: "i"},
		{Name: "db", Image: "i"},
		{Name: "aux", Image: "i"},
	}
	got, err := ServiceOrder(svcs)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"aux", "cache", "db"}, {"api"}, {"web"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if got, err := ServiceOrder(nil); err != nil || len(got) != 0 {
		t.Errorf("empty = %v, %v", got, err)
	}
	if _, err := ServiceOrder([]Service{{Name: "a", DependsOn: dep("b")}, {Name: "b", DependsOn: dep("a")}}); err == nil || !strings.Contains(err.Error(), "a -> b -> a") {
		t.Errorf("cycle: %v", err)
	}
	if _, err := ServiceOrder([]Service{{Name: "a", DependsOn: dep("ghost")}}); err == nil {
		t.Error("an unknown dependency was ordered")
	}
	if _, err := ServiceOrder([]Service{{Name: "a"}, {Name: "a"}}); err == nil {
		t.Error("a repeated name was ordered")
	}
}

func TestMakeRequestWithServicesRoundTrips(t *testing.T) {
	in := MakeRequest{
		Location: "/work", Image: "dev:1",
		Services: []Service{{
			Name: "db", Image: "postgres:16", Command: []string{"a", "b"}, Entrypoint: []string{"e"}, Environment: map[string]string{"A": "b"},
			User: "1000", WorkingDir: "/w", Healthcheck: &ServiceHealthcheck{Test: []string{"CMD", "x"}, IntervalSeconds: 1.5, TimeoutSeconds: 2, StartPeriodSeconds: 3, Retries: 4},
			DependsOn: []ServiceDependency{{Name: "q", Condition: ServiceHealthy}}, Tmpfs: []string{"/t"},
			Volumes: []ServiceVolume{{Name: "v", Target: "/d", ReadOnly: true}}, Limits: MakeLimits{CPUs: 1, MemoryBytes: 2, PIDs: 3}, Expose: []int{5432},
		}},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out MakeRequest
	if err := json.Unmarshal(data, &out); err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip: %+v, %v\n%s", out, err, data)
	}
	for _, key := range []string{`"services"`, `"depends_on"`, `"working_dir"`, `"interval_seconds"`, `"read_only"`, `"start_period_seconds"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("no %s in %s", key, data)
		}
	}
	// A request with none leaves the member out.
	data, _ = json.Marshal(MakeRequest{Location: "/w"})
	if strings.Contains(string(data), "services") {
		t.Errorf("an empty request names services: %s", data)
	}
}

func TestDefaultServiceCaps(t *testing.T) {
	c := DefaultServiceCaps()
	if c.MaxServices != 8 || c.MaxVolumes != 8 || c.MaxEnvBytes != 64<<10 || c.MaxLimits != (MakeLimits{CPUs: 2, MemoryBytes: 2 << 30, PIDs: 512}) || c.Default != (MakeLimits{CPUs: 1, MemoryBytes: 512 << 20, PIDs: 256}) || c.MaxTotal != (MakeLimits{CPUs: 4, MemoryBytes: 4 << 30, PIDs: 1024}) || len(c.Images) != 0 || c.AnyImage {
		t.Errorf("%+v", c)
	}
}

func TestImagesMatchExactlyOrByTagWildcard(t *testing.T) {
	tests := []struct {
		list  []string
		image string
		want  bool
	}{
		{[]string{"postgres:16"}, "postgres:16", true},
		{[]string{"postgres:16"}, "postgres:15", false},
		{[]string{"postgres:*"}, "postgres:16-alpine", true},
		{[]string{"ghcr.io/o/x:*"}, "ghcr.io/o/x:1", true},
		{[]string{"ghcr.io/o/x:*"}, "ghcr.io/o/x", false},
		{[]string{"localhost:5000/x:*"}, "localhost:5000/x:2", true},
		{[]string{"localhost:*"}, "localhost:5000/x:2", false},
		{[]string{"postgres:*"}, "postgres@sha256:" + strings.Repeat("a", 64), false},
		{[]string{"postgres@sha256:" + strings.Repeat("a", 64)}, "postgres@sha256:" + strings.Repeat("a", 64), true},
		{[]string{":*"}, "x:1", false},
		{nil, "postgres:16", false},
	}
	for _, tc := range tests {
		if got := imageAllowed(tc.list, tc.image); got != tc.want {
			t.Errorf("imageAllowed(%v, %q) = %t, want %t", tc.list, tc.image, got, tc.want)
		}
	}
}

// ValidateServices never puts a value of a service into an error: only names, keys and numbers.
func TestValidateServicesErrorsNeverQuoteAValue(t *testing.T) {
	base := func(mod func(s *Service)) []Service {
		s := Service{Name: "db", Image: "x"}
		mod(&s)
		return []Service{s}
	}
	tests := []struct {
		name string
		svcs []Service
	}{
		{"user", base(func(s *Service) { s.User = "S3CRET bad" })},
		{"working dir", base(func(s *Service) { s.WorkingDir = "S3CRET" })},
		{"working dir unclean", base(func(s *Service) { s.WorkingDir = "/S3CRET/../x" })},
		{"tmpfs", base(func(s *Service) { s.Tmpfs = []string{"S3CRET"} })},
		{"tmpfs twice", base(func(s *Service) { s.Tmpfs = []string{"/S3CRET", "/S3CRET"} })},
		{"volume target", base(func(s *Service) { s.Volumes = []ServiceVolume{{Name: "v", Target: "S3CRET"}} })},
		{"volume target twice", base(func(s *Service) {
			s.Volumes = []ServiceVolume{{Name: "v", Target: "/S3CRET"}, {Name: "w", Target: "/S3CRET"}}
		})},
		{"depends condition", []Service{{Name: "db", Image: "x"}, {Name: "web", Image: "x", DependsOn: []ServiceDependency{{Name: "db", Condition: "S3CRET"}}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateServices(tc.svcs, ServiceCaps{AnyImage: true})
			if err == nil {
				t.Fatal("not refused")
			}
			if strings.Contains(err.Error(), "S3CRET") {
				t.Errorf("the error quotes a value: %v", err)
			}
		})
	}
	if err := ServicePathError("S3CRET"); err == nil || strings.Contains(err.Error(), "S3CRET") {
		t.Errorf("ServicePathError = %v", err)
	}
}
