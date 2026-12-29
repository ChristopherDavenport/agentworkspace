package container

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Runtime is the isolation runtime a container runs under, named as what it
// is. docker's runtime name may differ (Config.RuntimeName).
type Runtime string

const (
	// RuntimeRunsc is gVisor's runsc: a sandbox with its own kernel.
	RuntimeRunsc Runtime = "runsc"
	// RuntimeKata is Kata Containers: a sandbox in a lightweight virtual
	// machine, with its own kernel.
	RuntimeKata Runtime = "kata"
	// RuntimeRunc is runc: the containers share this machine's kernel.
	RuntimeRunc Runtime = "runc"
)

// NetworkMode is a container's network mode: NetworkNone or NetworkAllow.
type NetworkMode string

// NetworkNone is no network at all: the container has no route out.
const NetworkNone NetworkMode = "none"

// NetworkAllow is the network to the hosts a Network names, reached through
// the egress proxy sidecar a Config.Proxy describes, and nothing else.
const NetworkAllow NetworkMode = "allow"

// Network is a container's network: its mode and the hosts it may reach.
// Validate accepts NetworkNone with no hosts, and NetworkAllow with hosts
// that are valid Allow entries (see ProxyRules) and a Config.Proxy.
type Network struct {
	// Mode is the network mode.
	Mode NetworkMode
	// Hosts are the hosts an allow mode may reach, each an exact name, a
	// *.domain, or * alone, with an optional :port (see ProxyRules: a name with
	// no port takes 80 and 443). None is allowed beside NetworkNone.
	Hosts []string
}

// Mount is a host path or a named volume mounted in the container.
type Mount struct {
	// Source is an absolute host path for a bind mount, or the name of a
	// volume when Volume is set.
	Source string
	// Target is where the mount is in the container: an absolute, clean
	// path.
	Target string
	// ReadOnly mounts it read-only; otherwise it is read-write.
	ReadOnly bool
	// Volume says Source is a named volume, not a host path.
	Volume bool
	// Role is what the mount is for in the place statement. Empty is
	// project.
	Role workspace.MountRole
}

// Tmpfs is a writable memory mount in the container, with exec allowed.
type Tmpfs struct {
	// Path is where the mount is in the container: an absolute, clean
	// path.
	Path string
	// SizeBytes caps the mount's size, in bytes. Zero leaves docker's
	// default, which is no cap of its own; the container's memory limit
	// still holds.
	SizeBytes int64
	// Mode is the mount's permission bits, with os.ModeSticky for the
	// sticky bit. Zero means 01777, as /tmp has. Validate refuses any bit
	// beyond the permissions and the sticky bit.
	Mode os.FileMode
}

// Limits are a container's resource limits. Each must be positive: a
// container with no limit is not one this package makes.
type Limits struct {
	// CPUs is the number of CPUs the container may use.
	CPUs float64
	// MemoryBytes is the memory the container may use, in bytes. The
	// container gets no swap beyond it.
	MemoryBytes int64
	// PIDs is the number of processes the container may run.
	PIDs int64
}

// Config is a container's configuration: what docker is asked to make, and
// the command lines that make and run it.
type Config struct {
	// Image is the image reference the container runs.
	Image string
	// Runtime is the isolation runtime, named as what it is.
	Runtime Runtime
	// RuntimeName is docker's runtime name when it is not Runtime's own,
	// such as a Kata runtime configured as "kata-qemu". It must name the
	// same runtime as Runtime. Empty means Runtime.
	RuntimeName string
	// User is the uid:gid the container's processes run as. Neither the uid
	// nor the gid may be 0.
	User string
	// Name is the container's name, which docker's exec names it by.
	Name string
	// WorkDir is the absolute directory the container's commands start in.
	WorkDir string
	// Env are NAME=value entries added to the container's environment. Docker
	// applies the image's own ENV to every container made from the image
	// first, so Env adds to it, and an entry whose name the image also sets
	// takes Env's value. ImageEnv reads the image's variables.
	Env []string
	// SecretEnv are the names of variables whose values are secret. It sets
	// nothing itself. An environment entry, of Env or of a command's env,
	// whose name is listed is passed to docker as -e NAME, and its value is
	// put in the environment of the docker process that takes that command
	// line (EnvDocker), so the value is never in a command line. A name with
	// no entry in Env is fine: a command's env may set it later.
	//
	// The value is still visible to docker inspect, to anyone who can use
	// the docker socket, and to the container's own processes. The command
	// line builders (RunArgs, RunArgsVia, OneShotArgs, OneShotArgsVia,
	// ExecArgv, ExecArgvStdin, Container.ExecArgv) return arguments alone and
	// refuse an entry whose name is listed; New, Run, RunStream and
	// Container.Exec carry it, and refuse a Docker that is not an EnvDocker.
	// Validate refuses a name that is not a variable name, one given twice,
	// and one that would change the docker command itself: PATH, HOME,
	// TMPDIR, the proxy variables (HTTP_PROXY, HTTPS_PROXY, NO_PROXY and
	// ALL_PROXY, in either case), SSL_CERT_FILE, SSL_CERT_DIR,
	// GLIBC_TUNABLES, HOSTALIASES, LOCALDOMAIN, RES_OPTIONS and BASH_ENV, and
	// names starting with DOCKER_, LD_, DYLD_, SSH_, XDG_ or GODEBUG. That
	// list cannot be complete: a value is put in the environment of the
	// docker command itself, so a name that a docker wrapper, a credential
	// helper or any other program on that path reads is the caller's to
	// avoid. A listed name with an empty value is allowed here.
	//
	// New records the names, never a value, in the container's SecretEnvLabel;
	// Attach reads them back, so an attached container's Exec passes a listed
	// name as -e NAME with the value in docker's own environment, as one New
	// made does. A container made with no SecretEnv has the label empty, set so
	// that an image's own label is not read for it, and its attached Exec passes
	// every env entry in the command line: give it no secret.
	SecretEnv []string
	// Mounts are the host paths and volumes mounted in the container.
	Mounts []Mount
	// Tmpfs are the writable memory mounts, each with exec allowed.
	Tmpfs []Tmpfs
	// Network is the container's network.
	Network Network
	// ServiceNetwork says the place has services (StartServices) on the network
	// ServiceNetworkName(Name): with NetworkNone the place's network is that one, with
	// NetworkAllow the place is also connected to it once it runs. The services must
	// be started first. The names of the services are ServiceNames.
	ServiceNetwork bool
	// ServicesOf names a place, other than this container, whose services' network
	// (ServiceNetworkName) the container joins with NetworkNone, as the steps of a plan
	// run join the network of the run's own services. The services are started first by
	// whoever owns them and end with them: the container ends nothing of theirs. Not
	// with ServiceNetwork or NetworkAllow.
	ServicesOf string
	// ServiceNames are the services' names, which the place reaches by name: an allow
	// network's proxy bypass list takes them. Only with ServiceNetwork.
	ServiceNames []string
	// Group, when set, joins the container to the network it shares with the other
	// members of a group (see Group), beside whatever network it has. Only New makes such
	// a container: a one-shot run and a Starter's process join none.
	Group *Group
	// Proxy is the egress sidecar an allow network goes through. It is
	// required with NetworkAllow and refused with NetworkNone.
	Proxy *ProxySidecar
	// Limits are the container's resource limits.
	Limits Limits
	// Labels are docker labels the container carries, beside the one every
	// container this package makes carries.
	Labels map[string]string
}

var (
	// token is a word docker takes as one argument: not empty, not
	// starting with a dash, and with no white space.
	token = regexp.MustCompile(`^[^-\s]\S*$`)
	// serviceHostName is the name of a service, as a host name label.
	serviceHostName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

	// userPattern is uid:gid, in decimal; the uid is the first group.
	userPattern = regexp.MustCompile(`^(\d+):(\d+)$`)
	// envName is an environment variable name.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// containerName is a name docker accepts for a container: at least two
	// characters, as docker refuses one.
	containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)
	// volumeName is a name docker accepts for a volume, at least two
	// characters; a name it would read as a path (one with a slash or a
	// leading dot) is refused.
	volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)
)

// Validate reports every way c cannot make a container: a missing or
// malformed image, name, user, work directory, network or limit, a runtime
// that is not one of the three or a runtime name of another one's family, an
// environment entry that is not NAME=value, a path that is not absolute and
// clean, a mount without a usable source, a bind source that does not exist
// or that no container may take (see source), a user whose uid or gid is 0,
// two mounts or tmpfs paths at one target, a label without a key, and a mount
// role no mount may carry. It returns nil for a valid configuration, and it
// reports all the problems it finds, joined.
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("container: "+format, args...))
	}

	switch {
	case c.Image == "":
		bad("image is required")
	case !token.MatchString(c.Image):
		bad("image %q is not an image reference", c.Image)
	}

	errs = append(errs, nameError(c.Name))
	if c.ServicesOf != "" {
		errs = append(errs, nameError(c.ServicesOf))
		if c.ServiceNetwork || c.Network.Mode != NetworkNone {
			bad("ServicesOf is for a container with network none and no services of its own")
		}
	}
	if !c.ServiceNetwork && len(c.ServiceNames) > 0 {
		bad("ServiceNames need ServiceNetwork")
	}
	for _, n := range c.ServiceNames {
		if !serviceHostName.MatchString(n) {
			bad("service name %q is not a host name label", n)
		}
	}

	if c.Group != nil {
		errs = append(errs, c.Group.check(c))
	}

	switch c.Runtime {
	case RuntimeRunsc, RuntimeKata, RuntimeRunc:
	default:
		bad("runtime %q is not runsc, kata or runc", c.Runtime)
	}
	if c.RuntimeName != "" {
		switch family := runtimeFamily(c.RuntimeName); {
		case !token.MatchString(c.RuntimeName):
			bad("runtime name %q is not a docker runtime name", c.RuntimeName)
		case family != "" && family != c.Runtime:
			bad("runtime name %q is the %s runtime, not %q", c.RuntimeName, family, c.Runtime)
		}
	}

	errs = append(errs, userError(c.User))

	if !containerPath(c.WorkDir) {
		bad("workdir %q is not an absolute, clean path without ':', ',' or quotes", c.WorkDir)
	}

	switch c.Network.Mode {
	case NetworkNone:
		if len(c.Network.Hosts) > 0 {
			bad("network hosts %q need an allow mode", c.Network.Hosts)
		}
		if c.Proxy != nil {
			bad("a proxy needs network allow, and this network is none")
		}
	case NetworkAllow:
		if len(c.Network.Hosts) == 0 {
			bad("network allow names no hosts")
		}
		for _, h := range c.Network.Hosts {
			if err := validHostPattern(h); err != nil {
				bad("network host %q: %v", h, err)
			}
		}
		if c.Proxy == nil {
			bad("network allow needs a proxy")
		} else if err := c.Proxy.validate(); err != nil {
			errs = append(errs, err)
		}
	default:
		bad("network mode %q is not none or allow", c.Network.Mode)
	}

	for i, e := range c.Env {
		if !envEntryValid(e) {
			bad("%s", envEntryError(i, e))
		}
		if name, _, _ := strings.Cut(e, "="); c.Network.Mode == NetworkAllow && proxyEnvName[name] {
			bad("an environment entry sets %s, which the proxy sets for a network allow", name)
		}
	}

	seenSecret := make(map[string]bool, len(c.SecretEnv))
	for i, n := range c.SecretEnv {
		// A name that is not one is reported by its position: it may be a
		// value given by mistake.
		switch {
		case !envName.MatchString(n):
			bad("secret environment entry %d is not a variable name", i)
		case seenSecret[n]:
			bad("secret environment name %q is given twice", n)
		case reservedSecretName(n):
			bad("secret environment name %q would change the docker command itself, so it cannot be a secret", n)
		}
		seenSecret[n] = true
	}

	// targets holds every path a mount or tmpfs puts in the container, so
	// two of them at one path are refused.
	var targets []string
	for _, t := range c.Tmpfs {
		if !containerPath(t.Path) {
			bad("tmpfs %q is not an absolute, clean path without ':', ',' or quotes", t.Path)
		}
		if t.SizeBytes < 0 {
			bad("tmpfs %q: size %d bytes is negative", t.Path, t.SizeBytes)
		}
		if t.Mode&^(os.ModePerm|os.ModeSticky) != 0 {
			bad("tmpfs %q: mode %v has bits beyond the permissions and the sticky bit", t.Path, t.Mode)
		}
		targets = append(targets, t.Path)
	}

	for _, m := range c.Mounts {
		switch {
		case m.Source == "":
			bad("mount %q has no source", m.Target)
		case m.Volume:
			if !volumeName.MatchString(m.Source) {
				bad("mount %q: volume source %q is not a volume name", m.Target, m.Source)
			}
		default:
			if _, err := m.source(); err != nil {
				bad("mount %q: %v", m.Target, err)
			}
		}
		if !containerPath(m.Target) {
			bad("mount target %q is not an absolute, clean path without ':', ',' or quotes", m.Target)
		}
		targets = append(targets, m.Target)
		switch m.Role {
		case "", workspace.RoleProject, workspace.RoleCache, workspace.RoleState:
		default:
			bad("mount %q role %q is not project, cache or state", m.Target, m.Role)
		}
	}
	seen := make(map[string]bool, len(targets))
	for _, p := range targets {
		if seen[p] {
			bad("container path %q is given twice, by two mounts or tmpfs paths", p)
		}
		seen[p] = true
	}

	if !(c.Limits.CPUs > 0) {
		bad("limits: cpus %v is not positive", c.Limits.CPUs)
	}
	if c.Limits.MemoryBytes <= 0 {
		bad("limits: memory %d bytes is not positive", c.Limits.MemoryBytes)
	}
	if c.Limits.PIDs <= 0 {
		bad("limits: pids %d is not positive", c.Limits.PIDs)
	}

	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		switch {
		case k == "":
			bad("label key is empty")
		case strings.Contains(k, "="):
			bad("label key %q holds '='", k)
		case k == label:
			bad("label key %q is reserved for the containers this package makes", k)
		}
	}

	return errors.Join(errs...)
}

// hostEnv is what a bind mount's check reads from the host: the home
// directory, the docker sockets the usual paths name, and the environment.
// Tests replace it; nothing else does.
type hostEnv struct {
	home    func() (string, error)
	sockets []string
	lookup  func(key string) (string, bool)
}

// host is the real host's view.
var host = hostEnv{
	home:    os.UserHomeDir,
	sockets: []string{"/var/run/docker.sock", "/run/docker.sock"},
	lookup:  os.LookupEnv,
}

// systemTrees are the host's trees a container may not mount, nor anything
// in: the runtime and kernel directories. A tree may itself be a link (macOS's
// /var/run is one, to /private/var/run), so refusedSource also compares a
// source with what each tree resolves to.
var systemTrees = []string{"/run", "/var/run", "/proc", "/sys", "/dev"}

// source is the resolved host path of the bind mount m. It refuses a Source
// that is not absolute or has docker's separators in it, one that does not
// exist, one whose resolved path has them, one refusedSource refuses, and one
// that is a link or goes through one: the error names the resolved path to
// give instead, which is the only path mounted. A Source docker would read as
// a volume name is refused, not mounted.
//
// A link is refused, not followed: the box could swap a directory in its
// project for a link to ~/.config, and a later mount of that path would follow
// it. resolveSource is the check; CheckSource runs it for a path a caller
// mounts by other means.
func (m Mount) source() (string, error) {
	return resolveSource(m.Source)
}

// resolveSource is the resolved host path a bind source src names, or the
// error that refuses it: the rules of Mount.source, shared with CheckSource so
// the two cannot drift. src must be absolute and clean of docker's separators,
// may not be a link nor go through one, and must not be refused by
// refusedSource.
func resolveSource(src string) (string, error) {
	if !path.IsAbs(src) || !dockerSafe(src) {
		return "", fmt.Errorf("source %q is not an absolute host path without ':', ',' or quotes; docker reads a bare name as a volume", src)
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", fmt.Errorf("source %q does not exist or cannot be followed: %w", src, err)
	}
	if !dockerSafe(resolved) {
		return "", fmt.Errorf("source %q resolves to %q, which has ':', ',' or quotes", src, resolved)
	}
	if why := refusedSource(resolved); why != "" {
		return "", fmt.Errorf("source %q is refused: %s", src, why)
	}
	if resolved != path.Clean(src) {
		return "", fmt.Errorf("source %q goes through a link; give the resolved path %q instead", src, resolved)
	}
	return resolved, nil
}

// refusedSource says why a bind mount of src is refused, or is "" when it is
// allowed. src is a resolved, clean absolute path. A bind of the root gives
// the container the host; of the user's home directory, or of a directory
// that holds it, the user's files; of a system tree (/run, /var/run, /proc,
// /sys, /dev, or anything under one), the kernel and the runtime; and of a
// directory that is or holds a docker socket, the docker daemon. A path under
// the home directory is allowed. When the home directory cannot be found or
// resolved, every bind is refused, as none can be checked.
func refusedSource(src string) string {
	if src == "/" {
		return "the root directory"
	}
	home, err := host.home()
	if err != nil {
		return "the home directory is unknown, so it cannot be checked"
	}
	if home, err = filepath.EvalSymlinks(home); err != nil {
		return "the home directory cannot be resolved, so it cannot be checked"
	}
	if within(home, src) {
		return "the user's home directory, or a directory holding it"
	}
	for _, tree := range systemTrees {
		if within(src, tree) {
			return "a system directory: " + tree
		}
		if r, err := filepath.EvalSymlinks(tree); err == nil && within(src, r) {
			return "a system directory: " + tree
		}
	}
	for _, sock := range dockerSockets() {
		if within(sock, src) {
			return "a docker socket gives the container the docker daemon"
		}
	}
	return ""
}

// dockerSockets are the paths a docker socket may be at: the host's usual
// ones, DOCKER_HOST's path when it is a unix:// address, and
// $XDG_RUNTIME_DIR/docker.sock when that is set. Each is listed as named, and
// again resolved when it exists, so a link to a socket is refused as the
// socket is.
func dockerSockets() []string {
	cands := slices.Clone(host.sockets)
	if v, ok := host.lookup("DOCKER_HOST"); ok && strings.HasPrefix(v, "unix://") && v != "unix://" {
		cands = append(cands, strings.TrimPrefix(v, "unix://"))
	}
	if dir, ok := host.lookup("XDG_RUNTIME_DIR"); ok && dir != "" {
		cands = append(cands, dir+"/docker.sock")
	}
	var out []string
	for _, c := range cands {
		c = path.Clean(c)
		out = append(out, c)
		if r, err := filepath.EvalSymlinks(c); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// within reports whether p is dir or lies under it. Both are cleaned and the
// test is at a separator, so /srv/project is not within /srv/proj.
func within(p, dir string) bool {
	p, dir = path.Clean(p), path.Clean(dir)
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// nameError is the error for a name docker does not take as a container's
// name, or nil. Validate and ExecArgv share it.
func nameError(name string) error {
	switch {
	case name == "":
		return errors.New("container: name is required")
	case !containerName.MatchString(name):
		return fmt.Errorf("container: name %q is not a container name: letters, digits, '.', '_' and '-', at least two characters, starting with a letter or a digit", name)
	}
	return nil
}

// userError is the error for a user that is not uid:gid in decimal, or whose
// uid or gid is 0, or nil. Validate and ExecArgv share it. The gid is refused
// as the uid is: a box could leave a setgid file owned by group root in a
// read-write bind, which a process of the group root would then run.
func userError(user string) error {
	m := userPattern.FindStringSubmatch(user)
	switch {
	case m == nil:
		return fmt.Errorf("container: user %q is not uid:gid, in decimal", user)
	case isZeroID(m[1]):
		return fmt.Errorf("container: user %q is uid 0, root, which a container may not run as", user)
	case isZeroID(m[2]):
		return fmt.Errorf("container: user %q is gid 0, root's group, which a container may not run as: a box could leave a setgid file owned by group root in a read-write bind", user)
	}
	return nil
}

// isZeroID reports whether a decimal id is 0, with or without leading zeros.
func isZeroID(id string) bool {
	return strings.Trim(id, "0") == ""
}

// runtimeFamily is the runtime a docker runtime name belongs to: the root's
// RuntimeFamily, so the rule is one. It is "" for a name of none of the three.
func runtimeFamily(name string) Runtime {
	return Runtime(workspace.RuntimeFamily(name))
}

// envEntryValid reports whether e is NAME=value with a valid name. An entry
// with no '=' is refused: docker copies the host's variable of that name into
// the container, so the entry would leak the host's environment.
func envEntryValid(e string) bool {
	name, _, ok := strings.Cut(e, "=")
	return ok && envName.MatchString(name)
}

// envEntryError is the error text for the entry e, at position i of its list,
// that is not NAME=value. It never holds the entry's value: an entry with an
// '=' is named by what comes before it, and one without is named by its
// position, since its whole text may be a value given by mistake.
func envEntryError(i int, e string) string {
	if name, _, ok := strings.Cut(e, "="); ok {
		return fmt.Sprintf("environment entry named %q is not NAME=value with a valid name", name)
	}
	return fmt.Sprintf("environment entry %d has no '=', so it is not NAME=value", i)
}

// secretNamesReserved are the variable names, upper case, that a secret may
// not take, and secretPrefixesReserved the prefixes: each changes how the
// docker process runs or what it reaches. The lists cannot be complete: a
// secret's value is put in the environment of the docker command itself, so a
// name that some program in that path reads (a docker wrapper, a credential
// helper, a proxy setting of the host's own) is the caller's to avoid.
var (
	secretNamesReserved = []string{
		"PATH", "HOME", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
		// What the docker CLI's TLS, the C library's loader and resolver, and a
		// shell it may run read.
		"SSL_CERT_FILE", "SSL_CERT_DIR", "GLIBC_TUNABLES", "HOSTALIASES", "LOCALDOMAIN", "RES_OPTIONS", "BASH_ENV",
	}
	secretPrefixesReserved = []string{"DOCKER_", "LD_", "DYLD_", "SSH_", "XDG_", "GODEBUG"}
)

// reservedSecretName reports whether name may not be a secret's, in either case.
func reservedSecretName(name string) bool {
	up := strings.ToUpper(name)
	return slices.Contains(secretNamesReserved, up) ||
		slices.ContainsFunc(secretPrefixesReserved, func(p string) bool { return strings.HasPrefix(up, p) })
}

// containerPath reports whether p is an absolute, clean path with no ':',
// ',' or quote in it, the characters docker's mount and tmpfs arguments
// cannot take.
func containerPath(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && dockerSafe(p)
}

// dockerSafe reports whether p has none of ':', ',' or a double quote, the
// characters docker's mount and tmpfs arguments cannot take.
func dockerSafe(p string) bool {
	return !strings.ContainsAny(p, ":,\"")
}

// Place is the made part of the place statement the container is: its
// isolation (the runtime, as the place names it, and the user), its network
// (none, or allow with its hosts, which carries one note saying what the
// proxy lets through), its files (each mount at its target, each tmpfs as
// tmp) and its limits. Every member is made by this configuration, so each
// one carries workspace.SourceMade. Reach is empty, because the lifecycle,
// which ends the container's processes, is what says how far that reaches.
// Place does not validate c; call Validate first.
func (c Config) Place() workspace.Place {
	network := workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone}
	var notes []workspace.Note
	if c.Network.Mode == NetworkAllow {
		network = workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkAllow, Hosts: slices.Clone(c.Network.Hosts)}
		notes = []workspace.Note{{Source: workspace.SourceMade, Text: "only public addresses are reachable, through the egress proxy, on ports 80 and 443 unless a host names its port"}}
	}
	if c.ServiceNetwork {
		const text = "services run beside the place on an internal network with no route out, and are reached by their names"
		if c.Network.Mode == NetworkAllow {
			notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: text + "; the egress proxy is not used for them"})
		} else {
			network.Mode = workspace.NetworkInternal
			notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: text})
		}
	}
	if g := c.Group; g != nil {
		if network.Mode == workspace.NetworkNone {
			network.Mode = workspace.NetworkInternal
		}
		notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: g.note()})
	}
	files := workspace.Files{Source: workspace.SourceMade}
	for _, m := range c.Mounts {
		role := m.Role
		if role == "" {
			role = workspace.RoleProject
		}
		access := workspace.AccessRW
		if m.ReadOnly {
			access = workspace.AccessRO
		}
		files.Mounts = append(files.Mounts, workspace.Mount{Path: m.Target, Access: access, Role: role})
	}
	for _, t := range c.Tmpfs {
		files.Mounts = append(files.Mounts, workspace.Mount{Path: t.Path, Access: workspace.AccessRW, Role: workspace.RoleTmp})
	}
	return workspace.Place{
		Isolation: &workspace.Isolation{Source: workspace.SourceMade, Runtime: c.Runtime.place(), User: c.User},
		Network:   &network,
		Files:     &files,
		Limits: &workspace.Limits{
			Source:      workspace.SourceMade,
			CPUs:        c.Limits.CPUs,
			MemoryBytes: c.Limits.MemoryBytes,
			PIDs:        int(c.Limits.PIDs),
		},
		Notes: notes,
	}
}

// place is r as the place statement names its runtime: the same three
// names. A runtime this package does not know is empty, which the
// statement refuses.
func (r Runtime) place() workspace.Runtime {
	switch r {
	case RuntimeRunsc:
		return workspace.RuntimeRunsc
	case RuntimeKata:
		return workspace.RuntimeKata
	case RuntimeRunc:
		return workspace.RuntimeRunc
	}
	return ""
}
