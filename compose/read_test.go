package compose

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ChristopherDavenport/agentworkspace"
)

const honouredFile = `
version: "3.9"
name: shop
networks:
  default:
  back: {}
volumes:
  pgdata:
  cache: {}
services:
  db:
    image: postgres:16
    command: ["postgres", "-c", "fsync=off"]
    entrypoint: docker-entrypoint.sh
    environment:
      POSTGRES_PASSWORD: s3$$cret
      POSTGRES_DB: shop
      N: 5
      FLAG: true
    user: "postgres:postgres"
    working_dir: /var/lib/postgresql
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]
      interval: 5s
      timeout: 3s
      start_period: 1m30s
      retries: 5
    tmpfs: /run/postgresql
    volumes:
      - pgdata:/var/lib/postgresql/data
      - type: volume
        source: cache
        target: /cache
        read_only: true
    expose: [5432, "5433"]
    mem_limit: 512m
    cpus: 1.5
    pids_limit: 200
    networks: [back]
    restart: always
    container_name: shop-db
    labels:
      a: b
    init: true
  redis:
    image: redis:7
    command: redis-server --appendonly "no" 'x y'
    environment:
      - A=1
      - B=two=2
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      start_period: 500ms
    tmpfs:
      - /data
      - /tmp
    deploy:
      resources:
        limits:
          cpus: "0.5"
          memory: 1gb
          pids: 100
  app:
    image: example/app:1
    depends_on:
      db:
        condition: service_healthy
      redis:
  worker:
    image: example/worker:1
    depends_on: [db, redis]
    healthcheck:
      test: ["NONE"]
    volumes:
      - pgdata:/d:ro
  off:
    image: example/off:1
    healthcheck:
      disable: true
`

func TestReadHonoursEveryKeyInBothForms(t *testing.T) {
	got, notes, err := Read([]byte(honouredFile))
	if err != nil {
		t.Fatal(err)
	}
	want := []agentworkspace.Service{
		{
			Name: "db", Image: "postgres:16", Command: []string{"postgres", "-c", "fsync=off"}, Entrypoint: []string{"docker-entrypoint.sh"},
			Environment: map[string]string{"POSTGRES_PASSWORD": "s3$cret", "POSTGRES_DB": "shop", "N": "5", "FLAG": "true"},
			User:        "postgres:postgres", WorkingDir: "/var/lib/postgresql",
			Healthcheck: &agentworkspace.ServiceHealthcheck{Test: []string{"/bin/sh", "-c", "pg_isready -U postgres"}, IntervalSeconds: 5, TimeoutSeconds: 3, StartPeriodSeconds: 90, Retries: 5},
			Tmpfs:       []string{"/run/postgresql"},
			Volumes:     []agentworkspace.ServiceVolume{{Name: "pgdata", Target: "/var/lib/postgresql/data"}, {Name: "cache", Target: "/cache", ReadOnly: true}},
			Expose:      []int{5432, 5433}, Limits: agentworkspace.MakeLimits{CPUs: 1.5, MemoryBytes: 512 << 20, PIDs: 200},
		},
		{
			Name: "redis", Image: "redis:7", Command: []string{"redis-server", "--appendonly", "no", "x y"},
			Environment: map[string]string{"A": "1", "B": "two=2"},
			Healthcheck: &agentworkspace.ServiceHealthcheck{Test: []string{"redis-cli", "ping"}, StartPeriodSeconds: 0.5},
			Tmpfs:       []string{"/data", "/tmp"}, Limits: agentworkspace.MakeLimits{CPUs: 0.5, MemoryBytes: 1 << 30, PIDs: 100},
		},
		{Name: "app", Image: "example/app:1", DependsOn: []agentworkspace.ServiceDependency{{Name: "db", Condition: agentworkspace.ServiceHealthy}, {Name: "redis"}}},
		{Name: "worker", Image: "example/worker:1", DependsOn: []agentworkspace.ServiceDependency{{Name: "db"}, {Name: "redis"}}, Volumes: []agentworkspace.ServiceVolume{{Name: "pgdata", Target: "/d", ReadOnly: true}}},
		{Name: "off", Image: "example/off:1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("services:\n got %+v\nwant %+v", got, want)
	}
	wantNotes := []string{
		"version ignored: the file's format is read as it is",
		"name ignored: the environment names its own project",
		"networks: default ignored: the environment's network replaces it",
		"networks: back ignored: the environment's network replaces it",
		"db: networks overridden: the environment's network replaces it",
		"db: restart overridden: a service is not restarted behind the model's back",
		"db: container_name overridden: the environment names its containers",
		"db: labels overridden: the environment labels its containers",
		"db: init overridden: the environment decides it",
	}
	if !reflect.DeepEqual(notes, wantNotes) {
		t.Errorf("notes:\n got %q\nwant %q", notes, wantNotes)
	}
}

// refusals: a file, and a fragment every refusal of it must hold.
func TestReadRefusals(t *testing.T) {
	svc := func(body string) string { return "services:\n  db:\n    image: x\n" + body }
	tests := []struct {
		name, file string
		want       []string
	}{
		{"no services", "volumes: {}\n", []string{"services: required"}},
		{"services not a mapping", "services: [a]\n", []string{"services: must be a mapping"}},
		{"empty services", "services: {}\n", []string{"services: must be a mapping with at least one service"}},
		{"unknown top key", "services:\n  a: {image: x}\nfrobnicate: 1\n", []string{"frobnicate: not a top-level key this reader knows"}},
		{"secrets", "services:\n  a: {image: x}\nsecrets: {}\n", []string{"secrets: reads secrets"}},
		{"configs", "services:\n  a: {image: x}\nconfigs: {}\n", []string{"configs: reads files"}},
		{"include", "include: [a.yml]\nservices:\n  a: {image: x}\n", []string{"include: reads other files"}},
		{"extension key", "x-common: {}\nservices:\n  a: {image: x}\n", []string{"x-common: extension keys are not read"}},
		{"volume option", "volumes:\n  v:\n    driver: local\nservices:\n  a: {image: x}\n", []string{"volumes: v: driver"}},
		{"volume external", "volumes:\n  v:\n    external: true\nservices:\n  a: {image: x}\n", []string{"volumes: v: external"}},
		{"network option", "networks:\n  n:\n    external: true\nservices:\n  a: {image: x}\n", []string{"networks: n: external"}},
		{"service not a mapping", "services:\n  a: x\n", []string{"service a: must be a mapping"}},
		{"unknown service key", svc("    frobnicate: 1\n"), []string{"service db: frobnicate: not a key this reader knows"}},
		{"extension service key", svc("    x-note: 1\n"), []string{"service db: x-note: extension keys are not read"}},
		{"ports", svc("    ports: ['80:80']\n"), []string{"service db: ports: services are reached by name", "use expose"}},
		{"build", svc("    build: .\n"), []string{"service db: build: images are not built here"}},
		{"privileged", svc("    privileged: true\n"), []string{"service db: privileged:"}},
		{"cap_add", svc("    cap_add: [ALL]\n"), []string{"service db: cap_add:"}},
		{"env_file", svc("    env_file: a.env\n"), []string{"service db: env_file:", "environment"}},
		{"volumes_from", svc("    volumes_from: [a]\n"), []string{"service db: volumes_from:"}},
		{"pull_policy", svc("    pull_policy: always\n"), []string{"service db: pull_policy: the maker never pulls"}},
		{"image missing", "services:\n  db:\n    command: a\n", []string{"service db: image"}},
		{"command with a pipe", svc("    command: a | b\n"), []string{"service db: command:", "shell metacharacter", "list form"}},
		{"command with a dollar", svc("    command: echo $$HOME\n"), nil},
		{"command with a glob", svc("    command: ls *.go\n"), []string{"shell metacharacter"}},
		{"command unterminated", svc("    command: \"a 'b\"\n"), []string{"not closed"}},
		{"empty command list", svc("    command: []\n"), []string{"empty list"}},
		{"environment name alone", svc("    environment: [A]\n"), []string{"service db: environment:", "host's value"}},
		{"environment null", svc("    environment:\n      A:\n"), []string{"A has no value"}},
		{"environment twice", svc("    environment: [A=1, A=2]\n"), []string{"A is set twice"}},
		{"healthcheck without test", svc("    healthcheck:\n      interval: 5s\n"), []string{"service db: healthcheck: test is required"}},
		{"healthcheck start_interval", svc("    healthcheck:\n      test: [CMD, x]\n      start_interval: 1s\n"), []string{"healthcheck.start_interval: not read"}},
		{"healthcheck bad duration", svc("    healthcheck:\n      test: [CMD, x]\n      interval: soon\n"), []string{"healthcheck.interval", "is not a duration"}},
		{"healthcheck bad test", svc("    healthcheck:\n      test: [WHATEVER, x]\n"), []string{"healthcheck.test"}},
		{"depends_on restart", svc("    depends_on:\n      a:\n        restart: true\n"), []string{"a: restart is not read"}},
		{"depends_on required", svc("    depends_on:\n      a:\n        required: false\n"), []string{"a: required is not read"}},
		{"depends_on completed", svc("    depends_on:\n      a:\n        condition: service_completed_successfully\n"), []string{"service_completed_successfully is not read"}},
		{"tmpfs options", svc("    tmpfs: /t:size=1m\n"), []string{"service db: tmpfs:", "its size is the environment's"}},
		{"bind mount short", svc("    volumes: ['/host:/c']\n"), []string{"service db: volumes:", "a bind mount is not read"}},
		{"relative bind", svc("    volumes: ['./d:/c']\n"), []string{"path on the host"}},
		{"home bind", svc("    volumes: ['~/d:/c']\n"), []string{"path on the host"}},
		{"anonymous", svc("    volumes: ['/data']\n"), []string{"anonymous volume"}},
		{"undeclared volume", svc("    volumes: ['v:/c']\n"), []string{`"v" is not declared`}},
		{"volume option", "volumes:\n  v:\nservices:\n  db:\n    image: x\n    volumes: ['v:/c:z']\n", []string{"option is not read"}},
		{"long bind", svc("    volumes:\n      - type: bind\n        source: /h\n        target: /c\n"), []string{"the type is not read"}},
		{"long tmpfs type", svc("    volumes:\n      - type: tmpfs\n        target: /c\n"), []string{"the type is not read"}},
		{"long sub-options", "volumes:\n  v:\nservices:\n  db:\n    image: x\n    volumes:\n      - type: volume\n        source: v\n        target: /c\n        volume: {nocopy: true}\n", []string{"volume options are not read"}},
		{"long with no source", svc("    volumes:\n      - type: volume\n        target: /c\n"), []string{"no source"}},
		{"docker socket", "volumes:\n  v:\nservices:\n  db:\n    image: x\n    volumes: ['v:/var/run/docker.sock']\n", []string{"docker.sock"}},
		{"expose range", svc("    expose: ['8000-8010']\n"), []string{"ranges and protocols"}},
		{"expose udp", svc("    expose: ['53/udp']\n"), []string{"ranges and protocols"}},
		{"mem unit", svc("    mem_limit: 5x\n"), []string{"the unit is not"}},
		{"mem and deploy", svc("    mem_limit: 1g\n    deploy:\n      resources:\n        limits:\n          memory: 1g\n"), []string{"the memory limit is given twice"}},
		{"cpus twice", svc("    cpus: 1\n    deploy:\n      resources:\n        limits:\n          cpus: 1\n"), []string{"the cpu limit is given twice"}},
		{"pids twice", svc("    pids_limit: 1\n    deploy:\n      resources:\n        limits:\n          pids: 1\n"), []string{"the pids limit is given twice"}},
		{"deploy replicas", svc("    deploy:\n      replicas: 2\n"), []string{"deploy.replicas: not read"}},
		{"deploy reservations", svc("    deploy:\n      resources:\n        reservations: {}\n"), []string{"deploy.resources.reservations: not read"}},
		{"pids negative", svc("    pids_limit: -1\n"), []string{"pids_limit"}},
		{"too many services is not a read-time rule", "services:\n  a: {image: x}\n  b: {image: x}\n", nil},
		{"depends_on unknown", svc("    depends_on: [ghost]\n"), []string{`"ghost" is not a service`}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := Read([]byte(tc.file))
			if tc.want == nil {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("not refused")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

func TestReadRefusesYAMLHazards(t *testing.T) {
	deep := "services:\n  a:\n    image: x\n    environment:\n      A: " + strings.Repeat("[", 40) + strings.Repeat("]", 40) + "\n"
	tests := []struct {
		name, file, want string
	}{
		{"alias", "base: &b {image: x}\nservices:\n  a: *b\n", "alias"},
		{"anchor", "services:\n  a: &x\n    image: x\n", "anchor"},
		{"merge", "services:\n  a:\n    <<: {image: x}\n", "merge key"},
		{"non-string key", "services:\n  a:\n    image: x\n    1: y\n", "not a string"},
		{"bool key", "services:\n  a:\n    image: x\n    true: y\n", "not a string"},
		{"duplicate key", "services:\n  a:\n    image: x\n    image: y\n", `"image" is repeated`},
		{"duplicate service", "services:\n  a: {image: x}\n  a: {image: y}\n", `"a" is repeated`},
		{"two documents", "services:\n  a: {image: x}\n---\nservices:\n  b: {image: y}\n", "more than one document"},
		{"interpolation", "services:\n  a:\n    image: ${IMAGE}\n", "interpolation"},
		{"bare variable", "services:\n  a:\n    image: x\n    environment:\n      A: $HOME\n", "interpolation"},
		{"dollar then escape", "services:\n  a:\n    image: x\n    environment:\n      A: $$$\n", "interpolation"},
		{"in a key", "services:\n  a:\n    image: x\n    environment:\n      $A: 1\n", "interpolation"},
		{"custom tag", "services:\n  a:\n    image: !reset x\n", "a tag is not read"},
		{"depth", deep, "deeper than 32"},
		{"empty", "", "empty"},
		{"comments only", "# nothing\n", "empty"},
		{"not yaml", "services: [a\n", "not valid YAML"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svcs, _, err := Read([]byte(tc.file))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
			if svcs != nil {
				t.Error("services returned beside an error")
			}
		})
	}
	// Line numbers are named.
	_, _, err := Read([]byte("services:\n  a:\n    image: x\n    image: y\n"))
	if err == nil || !strings.Contains(err.Error(), "line 4") {
		t.Errorf("err = %v, want line 4", err)
	}
	// $$ is a dollar, and nothing else is.
	svcs, _, err := Read([]byte("services:\n  a:\n    image: x\n    environment:\n      A: a$$b$$$$c\n"))
	if err != nil || svcs[0].Environment["A"] != "a$b$$c" {
		t.Errorf("$$ = %v, %v", svcs, err)
	}
}

func TestReadRefusesTooLargeInputBeforeParsing(t *testing.T) {
	big := make([]byte, MaxInputBytes+1)
	for i := range big {
		big[i] = ' '
	}
	if _, _, err := Read(big); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("err = %v", err)
	}
	fsys := fstest.MapFS{"c.yml": {Data: []byte("services:\n  a: {image: x}\n")}, "big.yml": {Data: big}}
	if svcs, _, err := ReadFile(fsys, "c.yml"); err != nil || len(svcs) != 1 {
		t.Errorf("ReadFile = %v, %v", svcs, err)
	}
	if _, _, err := ReadFile(fsys, "big.yml"); err == nil {
		t.Error("ReadFile took a file over the bound")
	}
	if _, _, err := ReadFile(fsys, "missing.yml"); err == nil {
		t.Error("ReadFile of a missing file")
	}
}

func TestReadJoinsEveryRefusal(t *testing.T) {
	file := `
secrets: {}
frobnicate: 1
services:
  a:
    image: x
    ports: ["80:80"]
    build: .
    privileged: true
    volumes: ['/h:/c']
  b:
    command: "a | b"
    healthcheck: {interval: 1s}
`
	_, _, err := Read([]byte(file))
	if err == nil {
		t.Fatal("not refused")
	}
	for _, w := range []string{"secrets:", "frobnicate:", "service a: ports", "service a: build", "service a: privileged", "service a: volumes", "service b: command", "service b: healthcheck"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q:\n%v", w, err)
		}
	}
}

func TestSplitWords(t *testing.T) {
	tests := []struct {
		in   string
		want []string
		bad  bool
	}{
		{"a b  c", []string{"a", "b", "c"}, false},
		{`a "b c" 'd e'`, []string{"a", "b c", "d e"}, false},
		{`a\ b`, []string{"a b"}, false},
		{`"a\"b"`, []string{`a"b`}, false},
		{`'a"b'`, []string{`a"b`}, false},
		{`a"b c"d`, []string{"ab cd"}, false},
		{`--flag=value x`, []string{"--flag=value", "x"}, false},
		{`''`, []string{""}, false},
		{"a$$b", []string{"a$b"}, false},
		{`"a$$b"`, []string{"a$b"}, false},
		{`"a|b ; c"`, []string{"a|b ; c"}, false},
		{`a | b`, nil, true},
		{`a && b`, nil, true},
		{`a > f`, nil, true},
		{"a `b`", nil, true},
		{`a *`, nil, true},
		{`~/x`, nil, true},
		{`a # c`, nil, true},
		{`a!`, nil, true},
		{`(a)`, nil, true},
		{`{a,b}`, nil, true},
		{`"unclosed`, nil, true},
		{`'unclosed`, nil, true},
		{`a\`, nil, true},
		{"   ", nil, true},
	}
	for _, tc := range tests {
		got, err := splitWords(tc.in)
		if (err != nil) != tc.bad || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitWords(%q) = %q, %v; want %q, bad %t", tc.in, got, err, tc.want, tc.bad)
		}
	}
}

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"100": 100, "1b": 1, "1k": 1024, "1kb": 1024, "2m": 2 << 20, "2MB": 2 << 20, "1g": 1 << 30, "3GB": 3 << 30} {
		if got, err := parseBytes(in); err != nil || got != want {
			t.Errorf("parseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "m", "1.5g", "1t", "-1", "99999999999999999999", "9223372036854775807g"} {
		if _, err := parseBytes(in); err == nil {
			t.Errorf("parseBytes(%q) succeeded", in)
		}
	}
}

// allComposeServiceKeys is every key of a compose service this reader's authors know
// of: each must be honoured, overridden or refused with a reason, and none twice.
var allComposeServiceKeys = strings.Fields(`
annotations attach blkio_config build cap_add cap_drop cgroup cgroup_parent command configs container_name cpu_count
cpu_percent cpu_period cpu_quota cpu_rt_period cpu_rt_runtime cpu_shares cpus cpuset credential_spec depends_on deploy
develop device_cgroup_rules devices dns dns_opt dns_search domainname entrypoint env_file environment expose extends
external_links extra_hosts gpus group_add healthcheck hostname image init ipc isolation label_file labels links logging
mac_address mem_limit mem_reservation mem_swappiness memswap_limit models network_mode networks oom_kill_disable
oom_score_adj pid pids_limit platform ports post_start pre_stop privileged profiles provider pull_policy read_only
restart runtime scale secrets security_opt shm_size stdin_open stop_grace_period stop_signal storage_opt sysctls tmpfs
tty ulimits use_api_socket user userns_mode uts volumes volumes_from working_dir`)

func TestEveryComposeKeyHasOneClass(t *testing.T) {
	h, o, r := classes()
	in := func(list []string, k string) bool {
		for _, x := range list {
			if x == k {
				return true
			}
		}
		return false
	}
	for _, k := range allComposeServiceKeys {
		n := 0
		for _, l := range [][]string{h, o, r} {
			if in(l, k) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("key %q is in %d of honoured, overridden and refused, want one", k, n)
		}
	}
	// No class holds a key the list above lacks, so the lists stay the whole truth.
	for _, l := range [][]string{h, o, r} {
		for _, k := range l {
			if !in(allComposeServiceKeys, k) {
				t.Errorf("key %q is classified but missing from the list of compose keys", k)
			}
		}
	}
	// Every refused key has a reason, and an invented key is refused as not known.
	for _, k := range r {
		if refused[k] == "" {
			t.Errorf("refused key %q has no reason", k)
		}
	}
	for _, k := range []string{"frobnicate", "Image", "image ", "portz"} {
		_, _, err := Read([]byte("services:\n  a:\n    image: x\n    \"" + k + "\": 1\n"))
		if err == nil || !strings.Contains(err.Error(), "not a key this reader knows") {
			t.Errorf("invented key %q: %v", k, err)
		}
	}
}

func FuzzRead(f *testing.F) {
	f.Add([]byte(honouredFile))
	f.Add([]byte("services:\n  a: {image: x}\n"))
	f.Add([]byte("services:\n  a: &x\n    image: x\n  b: *x\n"))
	f.Add([]byte("services:\n  a:\n    image: x\n    command: \"a 'b\"\n"))
	f.Add([]byte("a: [[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[\n"))
	f.Add([]byte("---\n---\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		svcs, _, err := Read(data)
		if err == nil {
			if verr := agentworkspace.ValidateServices(svcs, agentworkspace.ServiceCaps{AnyImage: true}); verr != nil {
				t.Fatalf("Read took a file whose services do not validate: %v", verr)
			}
		} else if svcs != nil {
			t.Fatal("services beside an error")
		}
	})
}

// An error never quotes a value from the file: the file may sit where the model cannot
// read it, and the error text reaches the model.
func TestErrorsNeverQuoteAValue(t *testing.T) {
	svc := func(body string) string { return "services:\n  db:\n    image: x\n" + body }
	tests := []struct{ name, file string }{
		{"env with dollar", svc("    environment:\n      A: S3CRET$X\n")},
		{"env list with dollar", svc("    environment: ['A=S3CRET$X']\n")},
		{"env entry without =", svc("    environment: [S3CRET]\n")},
		{"command metachar", svc("    command: S3CRET | b\n")},
		{"command glob", svc("    command: S3CRET*\n")},
		{"entrypoint open quote", svc("    entrypoint: 'S3CRET\n")},
		{"entrypoint open dquote", svc("    entrypoint: \"S3CRET\n")},
		{"command trailing backslash", svc("    command: S3CRET\\\n")},
		{"healthcheck test shape", svc("    healthcheck:\n      test: [S3CRET, x]\n")},
		{"healthcheck duration", svc("    healthcheck:\n      test: [CMD, x]\n      interval: S3CRET\n")},
		{"healthcheck retries", svc("    healthcheck:\n      test: [CMD, x]\n      retries: S3CRET\n")},
		{"mem size", svc("    mem_limit: S3CRET\n")},
		{"mem unit", svc("    mem_limit: 5S3CRET\n")},
		{"cpus", svc("    cpus: S3CRET\n")},
		{"user", svc("    user: 'S3CRET bad'\n")},
		{"working_dir relative", svc("    working_dir: S3CRET/x\n")},
		{"tmpfs options", svc("    tmpfs: /S3CRET:size=1m\n")},
		{"tmpfs bad path", svc("    tmpfs: S3CRET\n")},
		{"volume short bind", svc("    volumes: ['/S3CRET:/c']\n")},
		{"volume short anonymous", svc("    volumes: ['/S3CRET']\n")},
		{"volume short too many", svc("    volumes: ['a:b:c:S3CRET']\n")},
		{"volume short option", "volumes:\n  v:\n" + svc("    volumes: ['v:/c:S3CRET']\n")},
		{"volume bad target", "volumes:\n  v:\n" + svc("    volumes: ['v:S3CRET']\n")},
		{"volume long type", svc("    volumes:\n      - type: S3CRET\n        target: /c\n")},
		{"port", svc("    expose: ['S3CRET']\n")},
		{"depends condition", svc("    depends_on:\n      other:\n        condition: S3CRET\n")},
		{"tag", svc("    command: !S3CRET x\n")},
		{"anchor", "services:\n  db:\n    image: &S3CRET x\n"},
		{"alias", "x: &S3CRET a\nservices:\n  db:\n    image: *S3CRET\n"},
		{"not yaml", "services: [S3CRET\n"},
		{"second document not yaml", "services:\n  db:\n    image: x\n---\nS3CRET: [\n"},
		{"dollar in value", svc("    image: S3CRET$x\n")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := Read([]byte(tc.file))
			if err == nil {
				t.Fatal("not refused")
			}
			if strings.Contains(err.Error(), "S3CRET") {
				t.Errorf("the error quotes a value: %v", err)
			}
		})
	}
}
