package compose

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ChristopherDavenport/agentworkspace"
)

// MaxInputBytes is the largest file Read takes. It is checked before the file is parsed.
const MaxInputBytes = 1 << 20

// maxDepth is the deepest nesting of a file.
const maxDepth = 32

// Read turns the compose file in data into services, in file order, and the notes on
// what it overrode or ignored, one line each. Its error joins every refusal, each
// "service <name>: <key>: <reason>" or "<top-level key>: <reason>". The services are
// nil when there is an error. The package documentation lists what is honoured,
// overridden and refused.
func Read(data []byte) ([]agentworkspace.Service, []string, error) {
	if len(data) > MaxInputBytes {
		return nil, nil, fmt.Errorf("compose: the file is %d bytes, at most %d", len(data), MaxInputBytes)
	}
	root, err := parse(data)
	if err != nil {
		return nil, nil, err
	}
	if errs := hazards(root); len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	r := &reader{volumes: map[string]bool{}}
	svcs := r.document(root)
	if len(r.errs) == 0 {
		if err := agentworkspace.ValidateServices(svcs, agentworkspace.ServiceCaps{AnyImage: true}); err != nil {
			r.errs = append(r.errs, err)
		}
	}
	if len(r.errs) > 0 {
		return nil, r.notes, errors.Join(r.errs...)
	}
	return svcs, r.notes, nil
}

// ReadFile is Read of the file name in fsys. The file is not read past MaxInputBytes.
func ReadFile(fsys fs.FS, name string) ([]agentworkspace.Service, []string, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxInputBytes+1))
	if err != nil {
		return nil, nil, err
	}
	return Read(data)
}

// parse is the one document of data as a node, or an error.
func parse(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("compose: the file is empty")
		}
		return nil, fmt.Errorf("compose: the file is not valid YAML%s", yamlLine(err))
	}
	var more yaml.Node
	switch err := dec.Decode(&more); {
	case err == nil:
		return nil, fmt.Errorf("compose: more than one document (the second begins at line %d)", more.Line)
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("compose: more than one document, and the second is not valid YAML%s", yamlLine(err))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New("compose: the file holds no document")
	}
	return doc.Content[0], nil
}

// hazards reports every property of the file's YAML that is refused whatever the keys:
// aliases, anchors, merge keys, custom tags, keys that are not strings, repeated keys,
// interpolation and depth.
func hazards(root *yaml.Node) []error {
	var errs []error
	deep := false
	var walk func(n *yaml.Node, depth int)
	walk = func(n *yaml.Node, depth int) {
		if depth > maxDepth {
			if !deep {
				errs = append(errs, fmt.Errorf("compose: nesting deeper than %d (line %d)", maxDepth, n.Line))
				deep = true
			}
			return
		}
		at := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("compose: "+format+" (line %d)", append(args, n.Line)...))
		}
		if n.Kind == yaml.AliasNode {
			at("an alias is not read")
			return
		}
		if n.Anchor != "" {
			at("an anchor is not read")
		}
		if n.Style&yaml.TaggedStyle != 0 && !strings.HasPrefix(n.Tag, "!!") {
			at("a tag is not read")
		}
		switch n.Kind {
		case yaml.ScalarNode:
			if badDollar(n.Value) {
				at("interpolation is not read: a value holds a $ that is not $$")
			}
		case yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c, depth+1)
			}
		case yaml.MappingNode:
			seen := map[string]bool{}
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i]
				switch {
				case k.Kind == yaml.AliasNode:
					walk(k, depth+1)
				case k.Tag == "!!merge" || (k.Kind == yaml.ScalarNode && k.Value == "<<" && k.Tag != "!!str"):
					errs = append(errs, fmt.Errorf("compose: a merge key (<<) is not read (line %d)", k.Line))
				case k.Kind != yaml.ScalarNode || k.Tag != "!!str":
					errs = append(errs, fmt.Errorf("compose: a mapping key that is not a string is not read (line %d)", k.Line))
				case seen[k.Value]:
					errs = append(errs, fmt.Errorf("compose: the key %q is repeated (line %d)", k.Value, k.Line))
				default:
					seen[k.Value] = true
					walk(k, depth+1)
				}
				walk(n.Content[i+1], depth+1)
			}
		}
	}
	walk(root, 1)
	return errs
}

// badDollar is whether s holds a "$" that is not part of a "$$" pair.
func badDollar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			i++
			continue
		}
		return true
	}
	return false
}

// text is the value of the scalar n with $$ read as $.
func text(n *yaml.Node) string { return strings.ReplaceAll(n.Value, "$$", "$") }

func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.Tag == "!!null" }

type pair struct {
	key string
	k   *yaml.Node
	v   *yaml.Node
}

func pairs(n *yaml.Node) []pair {
	var out []pair
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, pair{n.Content[i].Value, n.Content[i], n.Content[i+1]})
	}
	return out
}

// reader is the state of one Read.
type reader struct {
	errs    []error
	notes   []string
	volumes map[string]bool // declared at the top level
}

func (r *reader) fail(path, format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func (r *reader) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

var topRefused = map[string]string{
	"secrets":  "reads secrets from the host, which a service does not get",
	"configs":  "reads files from the host, which a service does not get",
	"include":  "reads other files, and this reader reads one",
	"profiles": "a compose feature that needs docker compose, which never runs here",
}

// document reads the root mapping.
func (r *reader) document(root *yaml.Node) []agentworkspace.Service {
	if root.Kind != yaml.MappingNode {
		r.fail("compose", "the file is not a mapping")
		return nil
	}
	var services *yaml.Node
	var kinds []pair
	for _, p := range pairs(root) {
		switch p.key {
		case "services":
			services = p.v
		case "version":
			r.note("version ignored: the file's format is read as it is")
		case "name":
			r.note("name ignored: the environment names its own project")
		case "volumes":
			kinds = append(kinds, p)
		case "networks":
			kinds = append(kinds, p)
		default:
			switch why, ok := topRefused[p.key]; {
			case ok:
				r.fail(p.key, "%s", why)
			case strings.HasPrefix(p.key, "x-"):
				r.fail(p.key, "extension keys are not read")
			default:
				r.fail(p.key, "not a top-level key this reader knows")
			}
		}
	}
	for _, p := range kinds {
		if p.key == "volumes" {
			r.topVolumes(p.v)
		} else {
			r.topNetworks(p.v)
		}
	}
	if services == nil {
		r.fail("services", "required")
		return nil
	}
	if services.Kind != yaml.MappingNode || len(services.Content) == 0 {
		r.fail("services", "must be a mapping with at least one service")
		return nil
	}
	var out []agentworkspace.Service
	for _, p := range pairs(services) {
		out = append(out, r.service(p))
	}
	return out
}

// topVolumes reads the top-level volumes: each is named and nothing else.
func (r *reader) topVolumes(n *yaml.Node) {
	if isNull(n) {
		return
	}
	if n.Kind != yaml.MappingNode {
		r.fail("volumes", "must be a mapping")
		return
	}
	for _, p := range pairs(n) {
		switch {
		case isNull(p.v), p.v.Kind == yaml.MappingNode && len(p.v.Content) == 0:
			r.volumes[p.key] = true
		case p.v.Kind == yaml.MappingNode:
			for _, o := range pairs(p.v) {
				r.fail("volumes: "+p.key, "%s: a volume is a name; its options (driver, driver_opts, external, name, labels) are the environment's", o.key)
			}
		default:
			r.fail("volumes: "+p.key, "must be empty")
		}
	}
}

// topNetworks reads the top-level networks, which the environment's replaces.
func (r *reader) topNetworks(n *yaml.Node) {
	if isNull(n) {
		return
	}
	if n.Kind != yaml.MappingNode {
		r.fail("networks", "must be a mapping")
		return
	}
	for _, p := range pairs(n) {
		switch {
		case isNull(p.v), p.v.Kind == yaml.MappingNode && len(p.v.Content) == 0:
			r.note("networks: %s ignored: the environment's network replaces it", p.key)
		case p.v.Kind == yaml.MappingNode:
			for _, o := range pairs(p.v) {
				r.fail("networks: "+p.key, "%s: a network's settings are the environment's", o.key)
			}
		default:
			r.fail("networks: "+p.key, "must be empty")
		}
	}
}

// svc is a service being read.
type svc struct {
	r    *reader
	name string
	path string
	s    agentworkspace.Service
	// the form each limit was given in, "" while unset
	cpuFrom, memFrom, pidFrom string
}

func (c *svc) fail(key, format string, args ...any) {
	c.r.errs = append(c.r.errs, fmt.Errorf("%s: %s: %s", c.path, key, fmt.Sprintf(format, args...)))
}

type handler func(c *svc, key string, v *yaml.Node)

var honoured map[string]handler

// overridden are the keys the environment decides: each is dropped with a note.
var overridden = map[string]string{
	"networks":          "the environment's network replaces it",
	"network_mode":      "the environment's network replaces it",
	"restart":           "a service is not restarted behind the model's back",
	"container_name":    "the environment names its containers",
	"labels":            "the environment labels its containers",
	"runtime":           "the environment's runtime applies",
	"hostname":          "the environment names its containers",
	"stop_grace_period": "the environment decides how a service is stopped",
	"stop_signal":       "the environment decides how a service is stopped",
	"init":              "the environment decides it",
	"tty":               "a service has no terminal",
	"stdin_open":        "a service has no terminal",
	"mem_reservation":   "only the limit is read",
	"mem_swappiness":    "the environment decides swap",
	"memswap_limit":     "the environment decides swap",
	"cpu_shares":        "only the limit is read",
}

// refused are the keys that are refused with a reason; any key not here, not honoured
// and not overridden is refused as not known.
var refused = map[string]string{}

func init() {
	group := func(why string, keys ...string) {
		for _, k := range keys {
			refused[k] = why
		}
	}
	group("services are reached by name on the environment's network and nothing is published on the host; use expose", "ports")
	group("images are not built here: build it first and name the image", "build")
	group("reads a file or a secret from the host: put the values in environment", "env_file", "secrets", "configs", "label_file")
	group("changes what a service may do on the host, which the environment decides", "privileged", "cap_add", "cap_drop", "devices", "pid", "ipc", "uts", "userns_mode", "security_opt", "sysctls", "cgroup", "cgroup_parent", "device_cgroup_rules", "isolation", "gpus", "group_add", "oom_kill_disable", "oom_score_adj", "credential_spec", "storage_opt", "blkio_config", "use_api_socket")
	group("a network setting, which the environment decides: services reach each other by name", "extra_hosts", "dns", "dns_search", "dns_opt", "links", "external_links", "mac_address", "domainname")
	group("shares another container's mounts: name the volume under volumes", "volumes_from")
	group("the environment decides logging and attaching", "logging", "attach", "annotations")
	group("the maker never pulls: the image must be on the host already", "platform", "pull_policy")
	group("a compose feature that needs docker compose, which never runs here", "profiles", "scale", "extends", "develop", "provider", "models", "post_start", "pre_stop")
	group("only the environment's limits apply", "shm_size", "ulimits", "cpu_count", "cpu_percent", "cpu_period", "cpu_quota", "cpu_rt_period", "cpu_rt_runtime", "cpuset")
	group("the environment decides whether a service's root file system is writable", "read_only")

	honoured = map[string]handler{
		"image":       (*svc).image,
		"command":     func(c *svc, k string, v *yaml.Node) { c.s.Command = c.argv(k, v) },
		"entrypoint":  func(c *svc, k string, v *yaml.Node) { c.s.Entrypoint = c.argv(k, v) },
		"environment": (*svc).environment,
		"user":        func(c *svc, k string, v *yaml.Node) { c.s.User = c.str(k, v) },
		"working_dir": func(c *svc, k string, v *yaml.Node) { c.s.WorkingDir = c.str(k, v) },
		"healthcheck": (*svc).healthcheck,
		"depends_on":  (*svc).dependsOn,
		"tmpfs":       (*svc).tmpfs,
		"volumes":     (*svc).volumeList,
		"expose":      (*svc).expose,
		"mem_limit":   func(c *svc, k string, v *yaml.Node) { c.memory(k, "mem_limit", v) },
		"cpus":        func(c *svc, k string, v *yaml.Node) { c.cpus(k, "cpus", v) },
		"pids_limit":  func(c *svc, k string, v *yaml.Node) { c.pids(k, "pids_limit", v) },
		"deploy":      (*svc).deploy,
	}
}

// service reads one service.
func (r *reader) service(p pair) agentworkspace.Service {
	c := &svc{r: r, name: p.key, path: "service " + p.key}
	c.s.Name = p.key
	if p.v.Kind != yaml.MappingNode {
		r.fail(c.path, "must be a mapping")
		return c.s
	}
	for _, kv := range pairs(p.v) {
		if h, ok := honoured[kv.key]; ok {
			h(c, kv.key, kv.v)
			continue
		}
		if why, ok := overridden[kv.key]; ok {
			r.note("%s: %s overridden: %s", p.key, kv.key, why)
			continue
		}
		switch why, ok := refused[kv.key]; {
		case ok:
			c.fail(kv.key, "%s", why)
		case strings.HasPrefix(kv.key, "x-"):
			c.fail(kv.key, "extension keys are not read")
		default:
			c.fail(kv.key, "not a key this reader knows")
		}
	}
	return c.s
}

// str is the scalar n as text, or a refusal.
func (c *svc) str(key string, n *yaml.Node) string {
	if n.Kind != yaml.ScalarNode || isNull(n) {
		c.fail(key, "must be a string")
		return ""
	}
	return text(n)
}

func (c *svc) image(key string, n *yaml.Node) { c.s.Image = c.str(key, n) }

// argv reads a command or an entrypoint: a list of strings, or a string split by
// shell-word rules where that is exact.
func (c *svc) argv(key string, n *yaml.Node) []string {
	switch {
	case isNull(n):
		return nil
	case n.Kind == yaml.SequenceNode:
		if len(n.Content) == 0 {
			c.fail(key, "an empty list is not read: leave the key out to use the image's")
			return nil
		}
		var out []string
		for _, e := range n.Content {
			if e.Kind != yaml.ScalarNode || isNull(e) {
				c.fail(key, "each element must be a string")
				return nil
			}
			out = append(out, text(e))
		}
		return out
	case n.Kind == yaml.ScalarNode:
		words, err := splitWords(n.Value)
		if err != nil {
			c.fail(key, "%v", err)
			return nil
		}
		return words
	}
	c.fail(key, "must be a list of strings or a string")
	return nil
}

const shellMeta = "|&;<>()`*?[]{}~#!"

// splitWords splits s as a shell splits a command line into words, for what it can do
// exactly: whitespace, single and double quotes and backslashes. It refuses what it
// cannot (an unquoted metacharacter), and "$$" is a literal "$".
func splitWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	in := false
	flush := func() {
		if in {
			words = append(words, cur.String())
			cur.Reset()
			in = false
		}
	}
	meta := func(c byte) error {
		return errors.New("the string form holds a shell metacharacter outside quotes, which a shell would act on: write the list form, or quote it")
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			flush()
			i++
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("a single quote is not closed")
			}
			cur.WriteString(s[i+1 : i+1+j])
			in = true
			i += j + 2
		case c == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				switch {
				case s[j] == '\\' && j+1 < len(s) && strings.IndexByte("\"\\$`", s[j+1]) >= 0:
					cur.WriteByte(s[j+1])
					j += 2
				case s[j] == '$' && j+1 < len(s) && s[j+1] == '$':
					cur.WriteByte('$')
					j += 2
				case s[j] == '$' || s[j] == '`':
					return nil, meta(s[j])
				default:
					cur.WriteByte(s[j])
					j++
				}
			}
			if j >= len(s) {
				return nil, errors.New("a double quote is not closed")
			}
			in = true
			i = j + 1
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("the string ends in a backslash")
			}
			cur.WriteByte(s[i+1])
			in = true
			i += 2
		case c == '$':
			if i+1 < len(s) && s[i+1] == '$' {
				cur.WriteByte('$')
				in = true
				i += 2
				continue
			}
			return nil, meta(c)
		case strings.IndexByte(shellMeta, c) >= 0:
			return nil, meta(c)
		default:
			cur.WriteByte(c)
			in = true
			i++
		}
	}
	flush()
	if len(words) == 0 {
		return nil, errors.New("the string holds no word: leave the key out to use the image's")
	}
	return words, nil
}

// environment reads a mapping of names to scalars, or a list of NAME=value.
func (c *svc) environment(key string, n *yaml.Node) {
	if isNull(n) {
		return
	}
	env := map[string]string{}
	set := func(name, value string) {
		if _, dup := env[name]; dup {
			c.fail(key, "%s is set twice", name)
			return
		}
		env[name] = value
	}
	switch n.Kind {
	case yaml.MappingNode:
		for _, p := range pairs(n) {
			if p.v.Kind != yaml.ScalarNode || isNull(p.v) {
				c.fail(key, "%s has no value: a name alone would pass the host's value, so it is refused", p.key)
				continue
			}
			set(p.key, text(p.v))
		}
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if e.Kind != yaml.ScalarNode || isNull(e) {
				c.fail(key, "each entry must be NAME=value")
				continue
			}
			name, value, ok := strings.Cut(text(e), "=")
			if !ok {
				c.fail(key, "an entry has no =: a name alone would pass the host's value, so it is refused")
				continue
			}
			set(name, value)
		}
	default:
		c.fail(key, "must be a mapping or a list of NAME=value")
		return
	}
	if len(env) > 0 {
		c.s.Environment = env
	}
}

// duration is the Go-style duration scalar n in seconds.
func (c *svc) duration(key string, n *yaml.Node) (float64, bool) {
	if n.Kind != yaml.ScalarNode || isNull(n) {
		c.fail(key, "must be a duration such as 5s, 1m30s or 500ms")
		return 0, false
	}
	d, err := time.ParseDuration(n.Value)
	if err != nil || d < 0 {
		c.fail(key, "is not a duration such as 5s, 1m30s or 500ms")
		return 0, false
	}
	return d.Seconds(), true
}

func (c *svc) integer(key string, n *yaml.Node) (int, bool) {
	if n.Kind != yaml.ScalarNode {
		c.fail(key, "must be a whole number")
		return 0, false
	}
	v, err := strconv.Atoi(n.Value)
	if err != nil || v < 0 {
		c.fail(key, "is not a whole number of at least 0")
		return 0, false
	}
	return v, true
}

// healthcheck reads a healthcheck; NONE and disable: true read as none.
func (c *svc) healthcheck(key string, n *yaml.Node) {
	if isNull(n) {
		return
	}
	if n.Kind != yaml.MappingNode {
		c.fail(key, "must be a mapping")
		return
	}
	h := &agentworkspace.ServiceHealthcheck{}
	disabled, haveTest := false, false
	for _, p := range pairs(n) {
		path := key + "." + p.key
		switch p.key {
		case "test":
			haveTest = true
			switch p.v.Kind {
			case yaml.ScalarNode:
				if isNull(p.v) {
					c.fail(path, "must not be null")
					continue
				}
				h.Test = []string{"/bin/sh", "-c", text(p.v)}
			case yaml.SequenceNode:
				var e []string
				ok := true
				for _, x := range p.v.Content {
					if x.Kind != yaml.ScalarNode || isNull(x) {
						ok = false
						break
					}
					e = append(e, text(x))
				}
				switch {
				case !ok || len(e) == 0:
					c.fail(path, "must be a non-empty list of strings")
				case e[0] == "NONE":
					disabled = true
				case e[0] == "CMD" && len(e) > 1:
					h.Test = e[1:]
				case e[0] == "CMD-SHELL" && len(e) == 2:
					h.Test = []string{"/bin/sh", "-c", e[1]}
				default:
					c.fail(path, "must be [CMD, arg...], [CMD-SHELL, string], [NONE] or a string")
				}
			default:
				c.fail(path, "must be a list or a string")
			}
		case "interval":
			if v, ok := c.duration(path, p.v); ok {
				h.IntervalSeconds = v
			}
		case "timeout":
			if v, ok := c.duration(path, p.v); ok {
				h.TimeoutSeconds = v
			}
		case "start_period":
			if v, ok := c.duration(path, p.v); ok {
				h.StartPeriodSeconds = v
			}
		case "retries":
			if v, ok := c.integer(path, p.v); ok {
				h.Retries = v
			}
		case "disable":
			switch p.v.Value {
			case "true":
				disabled = true
			case "false":
			default:
				c.fail(path, "must be true or false")
			}
		case "start_interval":
			c.fail(path, "not read: only interval, timeout, start_period and retries are")
		default:
			c.fail(path, "not a healthcheck key this reader knows")
		}
	}
	switch {
	case disabled:
	case !haveTest:
		c.fail(key, "test is required: the image's own healthcheck is not read")
	case len(h.Test) > 0:
		c.s.Healthcheck = h
	}
}

// dependsOn reads a list of names, or a mapping of names to conditions.
func (c *svc) dependsOn(key string, n *yaml.Node) {
	switch n.Kind {
	case yaml.ScalarNode:
		if isNull(n) {
			return
		}
		c.fail(key, "must be a list of names or a mapping")
	case yaml.SequenceNode:
		for _, e := range n.Content {
			if e.Kind != yaml.ScalarNode || isNull(e) {
				c.fail(key, "each entry must be a service name")
				continue
			}
			c.s.DependsOn = append(c.s.DependsOn, agentworkspace.ServiceDependency{Name: text(e)})
		}
	case yaml.MappingNode:
		for _, p := range pairs(n) {
			d := agentworkspace.ServiceDependency{Name: p.key}
			switch {
			case isNull(p.v):
			case p.v.Kind != yaml.MappingNode:
				c.fail(key, "%s: must be a mapping with a condition", p.key)
			default:
				for _, o := range pairs(p.v) {
					switch {
					case o.key == "condition":
						switch o.v.Value {
						case agentworkspace.ServiceStarted, agentworkspace.ServiceHealthy:
							d.Condition = o.v.Value
						case "service_completed_successfully":
							c.fail(key, "%s: condition service_completed_successfully is not read: a service that exits is not a service", p.key)
						default:
							c.fail(key, "%s: the condition is not service_started or service_healthy", p.key)
						}
					case o.key == "restart" || o.key == "required":
						c.fail(key, "%s: %s is not read", p.key, o.key)
					default:
						c.fail(key, "%s: %s is not a key this reader knows", p.key, o.key)
					}
				}
			}
			c.s.DependsOn = append(c.s.DependsOn, d)
		}
	default:
		c.fail(key, "must be a list of names or a mapping")
	}
}

// tmpfs reads a path or a list of paths.
func (c *svc) tmpfs(key string, n *yaml.Node) {
	var items []*yaml.Node
	switch n.Kind {
	case yaml.ScalarNode:
		if isNull(n) {
			return
		}
		items = []*yaml.Node{n}
	case yaml.SequenceNode:
		items = n.Content
	default:
		c.fail(key, "must be a path or a list of paths")
		return
	}
	for _, e := range items {
		if e.Kind != yaml.ScalarNode || isNull(e) {
			c.fail(key, "each entry must be a path")
			continue
		}
		p := text(e)
		if strings.Contains(p, ":") {
			c.fail(key, "an entry has options after the path: a tmpfs is a path, and its size is the environment's")
			continue
		}
		c.s.Tmpfs = append(c.s.Tmpfs, p)
	}
}

// volumeList reads the service's volumes, short and long forms.
func (c *svc) volumeList(key string, n *yaml.Node) {
	if isNull(n) {
		return
	}
	if n.Kind != yaml.SequenceNode {
		c.fail(key, "must be a list")
		return
	}
	for _, e := range n.Content {
		switch e.Kind {
		case yaml.ScalarNode:
			c.shortVolume(key, text(e))
		case yaml.MappingNode:
			c.longVolume(key, e)
		default:
			c.fail(key, "each entry must be a string or a mapping")
		}
	}
}

// volumeSource refuses a source that is not a volume declared at the top level.
func (c *svc) volumeSource(key, source string) bool {
	switch {
	case source == "":
		c.fail(key, "a volume with no source is an anonymous volume: name it under volumes")
	case strings.HasPrefix(source, "/") || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~"):
		c.fail(key, "a source is a path on the host: a bind mount is not read; name a volume under volumes")
	case !c.r.volumes[source]:
		c.fail(key, "volume %q is not declared under the top-level volumes", source)
	default:
		return true
	}
	return false
}

func (c *svc) shortVolume(key, s string) {
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 1:
		c.fail(key, "an entry is an anonymous volume: name one as name:/target")
		return
	case 2, 3:
	default:
		c.fail(key, "an entry is not name:/target[:ro|rw]")
		return
	}
	v := agentworkspace.ServiceVolume{Name: parts[0], Target: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			v.ReadOnly = true
		case "rw":
		default:
			c.fail(key, "an entry's option is not read: only ro and rw are")
			return
		}
	}
	if c.volumeSource(key, v.Name) {
		c.s.Volumes = append(c.s.Volumes, v)
	}
}

func (c *svc) longVolume(key string, n *yaml.Node) {
	var typ, source, target string
	var readOnly bool
	haveType, ok := false, true
	for _, p := range pairs(n) {
		switch p.key {
		case "type":
			haveType, typ = true, p.v.Value
		case "source":
			source = text(p.v)
		case "target":
			target = text(p.v)
		case "read_only":
			switch p.v.Value {
			case "true":
				readOnly = true
			case "false":
			default:
				c.fail(key, "read_only must be true or false")
				ok = false
			}
		case "bind", "volume", "tmpfs", "image":
			c.fail(key, "%s options are not read", p.key)
			ok = false
		default:
			c.fail(key, "%s is not a key of a volume this reader knows", p.key)
			ok = false
		}
	}
	switch {
	case !haveType:
		c.fail(key, "type is required, and it is volume")
		ok = false
	case typ != "volume":
		c.fail(key, "the type is not read: only volume is (not bind, npipe, cluster or image)")
		ok = false
	}
	if target == "" {
		c.fail(key, "target is required")
		ok = false
	}
	if ok && c.volumeSource(key, source) {
		c.s.Volumes = append(c.s.Volumes, agentworkspace.ServiceVolume{Name: source, Target: target, ReadOnly: readOnly})
	}
}

// expose reads ports: numbers or numeric strings, no ranges and no protocols.
func (c *svc) expose(key string, n *yaml.Node) {
	var items []*yaml.Node
	switch n.Kind {
	case yaml.ScalarNode:
		if isNull(n) {
			return
		}
		items = []*yaml.Node{n}
	case yaml.SequenceNode:
		items = n.Content
	default:
		c.fail(key, "must be a list of ports")
		return
	}
	for _, e := range items {
		p, err := strconv.Atoi(e.Value)
		if e.Kind != yaml.ScalarNode || err != nil {
			c.fail(key, "an entry is not a port number: ranges and protocols (/udp) are not read")
			continue
		}
		c.s.Expose = append(c.s.Expose, p)
	}
}

// memory reads a size: bytes, or a number with b, k, m, g, kb, mb or gb.
func (c *svc) memory(key, from string, n *yaml.Node) {
	if n.Kind != yaml.ScalarNode || isNull(n) {
		c.fail(key, "must be a size such as 512m or 1g")
		return
	}
	if c.memFrom != "" {
		c.fail(key, "the memory limit is given twice (%s and %s)", c.memFrom, from)
		return
	}
	c.memFrom = from
	v, err := parseBytes(n.Value)
	if err != nil {
		c.fail(key, "%v", err)
		return
	}
	c.s.Limits.MemoryBytes = v
}

var sizePattern = regexp.MustCompile(`^([0-9]+)([a-zA-Z]*)$`)

func parseBytes(s string) (int64, error) {
	m := sizePattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, errors.New("is not a size such as 512m or 1g")
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, errors.New("is too large")
	}
	mult := int64(1)
	switch strings.ToLower(m[2]) {
	case "", "b":
	case "k", "kb":
		mult = 1 << 10
	case "m", "mb":
		mult = 1 << 20
	case "g", "gb":
		mult = 1 << 30
	default:
		return 0, errors.New("the unit is not b, k, m, g, kb, mb or gb")
	}
	if n > math.MaxInt64/mult {
		return 0, errors.New("is too large")
	}
	return n * mult, nil
}

func (c *svc) cpus(key, from string, n *yaml.Node) {
	if n.Kind != yaml.ScalarNode || isNull(n) {
		c.fail(key, "must be a number")
		return
	}
	if c.cpuFrom != "" {
		c.fail(key, "the cpu limit is given twice (%s and %s)", c.cpuFrom, from)
		return
	}
	c.cpuFrom = from
	v, err := strconv.ParseFloat(n.Value, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		c.fail(key, "is not a number of at least 0")
		return
	}
	c.s.Limits.CPUs = v
}

func (c *svc) pids(key, from string, n *yaml.Node) {
	if c.pidFrom != "" {
		c.fail(key, "the pids limit is given twice (%s and %s)", c.pidFrom, from)
		return
	}
	c.pidFrom = from
	if v, ok := c.integer(key, n); ok {
		c.s.Limits.PIDs = v
	}
}

// deploy reads deploy.resources.limits and nothing else.
func (c *svc) deploy(key string, n *yaml.Node) {
	if isNull(n) {
		return
	}
	if n.Kind != yaml.MappingNode {
		c.fail(key, "must be a mapping")
		return
	}
	for _, p := range pairs(n) {
		if p.key != "resources" {
			c.fail(key+"."+p.key, "not read: only deploy.resources.limits is")
			continue
		}
		if p.v.Kind != yaml.MappingNode {
			c.fail(key+".resources", "must be a mapping")
			continue
		}
		for _, q := range pairs(p.v) {
			if q.key != "limits" {
				c.fail(key+".resources."+q.key, "not read: only deploy.resources.limits is")
				continue
			}
			if q.v.Kind != yaml.MappingNode {
				c.fail(key+".resources.limits", "must be a mapping")
				continue
			}
			for _, l := range pairs(q.v) {
				path := key + ".resources.limits." + l.key
				switch l.key {
				case "cpus":
					c.cpus(path, "deploy cpus", l.v)
				case "memory":
					c.memory(path, "deploy memory", l.v)
				case "pids":
					c.pids(path, "deploy pids", l.v)
				default:
					c.fail(path, "not read: only cpus, memory and pids are")
				}
			}
		}
	}
}

// classes are the three lists of service keys, for tests and the documentation.
func classes() (honouredKeys, overriddenKeys, refusedKeys []string) {
	for k := range honoured {
		honouredKeys = append(honouredKeys, k)
	}
	for k := range overridden {
		overriddenKeys = append(overriddenKeys, k)
	}
	for k := range refused {
		refusedKeys = append(refusedKeys, k)
	}
	slices.Sort(honouredKeys)
	slices.Sort(overriddenKeys)
	slices.Sort(refusedKeys)
	return
}

var yamlLinePattern = regexp.MustCompile(`line ([0-9]+)`)

// yamlLine is " (line N)" for the first line a YAML library's error names, and "" when it
// names none: the library's text may quote the file, which an error here never does.
func yamlLine(err error) string {
	if m := yamlLinePattern.FindStringSubmatch(err.Error()); m != nil {
		return " (line " + m[1] + ")"
	}
	return ""
}
