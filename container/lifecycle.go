package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ErrLocked is what New and Remove return when another open file holds the
// lock of the container's name, in this process or another.
var ErrLocked = errors.New("container: the lock is held")

// OwnerLabel is the label every container this package makes carries with its
// owner: the owner ID the lock directory keeps (see ownerOf). List, Remove and
// Sweep act only on the containers whose owner is the one their lock directory
// gives, so two lock directories never touch each other's containers.
const OwnerLabel = "io.github.christopherdavenport.agentworkspace.container.owner"

// SecretEnvLabel is the label New puts on every container it makes: the names
// of its configuration's SecretEnv, comma-separated, never a value, and empty
// when there are none. It is set even then because a container inherits its
// image's labels, and an image's value must not be read as this container's.
// Attach reads it back, so an attached container's Exec carries those names as
// New's does; an empty value is none.
const SecretEnvLabel = label + ".secret-env"

// secretEnvLabel is the value of SecretEnvLabel for names: the names alone.
func secretEnvLabel(names []string) string { return strings.Join(names, ",") }

// parseSecretEnvLabel reads the names back from a SecretEnvLabel value, with the
// rules Validate gives SecretEnv: each a variable name, none twice, none that
// would change the docker command itself. A value that breaks them is an error.
// The label holds names alone, so a value that is not one may be a secret put
// there by mistake: an entry that is not a name is reported by its position and
// the value is never quoted.
func parseSecretEnvLabel(v string) ([]string, error) {
	names := strings.Split(v, ",")
	seen := make(map[string]bool, len(names))
	for i, n := range names {
		switch {
		case !envName.MatchString(n):
			return nil, fmt.Errorf("container: the label %s is malformed: entry %d is not a variable name", SecretEnvLabel, i)
		case seen[n]:
			return nil, fmt.Errorf("container: the label %s is malformed: %q is given twice", SecretEnvLabel, n)
		case reservedSecretName(n):
			return nil, fmt.Errorf("container: the label %s is malformed: %q would change the docker command itself, so it cannot be a secret", SecretEnvLabel, n)
		}
		seen[n] = true
	}
	return names, nil
}

// ownerFile is the file in a lock directory that holds its owner ID.
const ownerFile = "owner"

// ownerIDPattern is an owner ID: 16 lowercase hex digits.
var ownerIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// runPrefix starts the name of every one-shot run's container.
const runPrefix = "agentworkspace-run-"

// fetchPrefix starts the name of every fetch's container (FetchRunner). A fetch's
// container is one-shot too: its lock file goes with it, and no recover runs
// before Sweep removes it.
const fetchPrefix = "agentworkspace-fetch-"

// procPrefix starts the name of every container a Starter makes, one for each
// process it starts or Exec it runs. Like a run's, its container keeps no work
// to take back: its lock file goes with it, and no recover runs before Sweep
// removes a leftover of a program that crashed.
const procPrefix = "agentworkspace-proc-"

// oneShotName reports whether name is a one-shot run's, a fetch's or a
// starter's container name, the names whose containers keep no work to take
// back.
func oneShotName(name string) bool {
	return strings.HasPrefix(name, runPrefix) || strings.HasPrefix(name, fetchPrefix) || strings.HasPrefix(name, procPrefix)
}

// Timings of the start and of Run's removal, vars so a test can shorten them.
var (
	// startWait is how long New waits for a started container to run.
	startWait = 30 * time.Second
	// pollEvery is how often New asks whether the container runs yet.
	pollEvery = 100 * time.Millisecond
	// removeWait bounds the docker rm that ends a cancelled Run's container.
	// It runs on a context of its own, so a cancelled context cannot stop it.
	removeWait = 5 * time.Second
)

// Option configures New, Run, Remove, List or Sweep. Each takes the ones
// it uses and ignores the rest.
type Option func(*options)

type options struct {
	docker  Docker
	lockDir string
	start   bool
	// orphanAge is how old service parts of a place with no lock file must be to be swept.
	orphanAge time.Duration
}

// WithServiceOrphanAge sets how old the parts of a place's services must be, by docker's
// created time, for SweepServices to remove them when their place has no lock file
// (ServiceOrphanAge by default). A test shortens it.
func WithServiceOrphanAge(d time.Duration) Option {
	return func(o *options) { o.orphanAge = d }
}

// WithStart makes Attach start a container that is stopped, as Stop leaves one,
// instead of refusing it with ErrNotRunning. Other calls ignore it.
func WithStart() Option {
	return func(o *options) { o.start = true }
}

// WithDocker runs the docker commands through d instead of the CLI. A test
// gives a fake.
func WithDocker(d Docker) Option {
	return func(o *options) { o.docker = d }
}

// WithLockDir keeps the lock files in dir, made when missing. The default is
// the one DefaultLockDir gives.
func WithLockDir(dir string) Option {
	return func(o *options) { o.lockDir = dir }
}

func newOptions(opts []Option) options {
	o := options{docker: CLI{}, orphanAge: ServiceOrphanAge}
	for _, f := range opts {
		f(&o)
	}
	return o
}

// DefaultLockDir is the lock directory when WithLockDir is not given:
// os.UserCacheDir()/agentworkspace/containers.
func DefaultLockDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("container: no lock directory: %w; give WithLockDir", err)
	}
	return filepath.Join(cache, "agentworkspace", "containers"), nil
}

// lockDirectory is o's lock directory, the default when none was given.
func (o options) lockDirectory() (string, error) {
	if o.lockDir != "" {
		return o.lockDir, nil
	}
	return DefaultLockDir()
}

// scope is the lock directory o names, and the owner label this process's
// containers carry in it.
func (o options) scope() (dir, owner string, err error) {
	dir, err = o.lockDirectory()
	if err != nil {
		return "", "", err
	}
	owner, err = ownerOf(dir)
	return dir, owner, err
}

// ownerOf is the owner label of the containers made with the lock directory
// dir. The owner is a random ID, made the first time and kept in the
// directory's owner file, so it does not depend on the host's name: a renamed
// machine keeps its containers. The directory is made when it is missing. A
// file that is not an owner ID is an error, not overwritten. The file is
// written whole under another name and linked into place, so a process that
// finds it never reads it half written, and of two processes making it at
// once, one link wins and both use its ID.
func ownerOf(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("container: lock directory: %w", err)
	}
	file := filepath.Join(dir, ownerFile)
	if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
		if err := makeOwnerFile(dir, file); err != nil {
			return "", err
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("container: owner file: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if !ownerIDPattern.MatchString(id) {
		return "", fmt.Errorf("container: owner file %s does not hold an owner ID of 16 lowercase hex digits", file)
	}
	return id, nil
}

// makeOwnerFile writes a new owner ID to a temporary file in dir and links it
// to file. A file already there, another process's, is left as it is.
func makeOwnerFile(dir, file string) error {
	id, err := newHexID()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ownerFile+".*")
	if err != nil {
		return fmt.Errorf("container: owner file: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(id + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Link(tmp.Name(), file)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("container: owner file: %w", err)
	}
	return nil
}

// newHexID is a random identifier of 16 lowercase hex digits: an owner ID, a
// starter's instance.
func newHexID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("container: random identifier: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// withOwner is a copy of labels with the owner label set to owner. Every key
// that begins with label is this package's: a caller may not set one, the
// owner label included, and a sidecar's own label is one of them.
func withOwner(labels map[string]string, owner string) (map[string]string, error) {
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if strings.HasPrefix(k, label) {
			return nil, fmt.Errorf("container: label key %q is reserved: the keys beginning with %q are this package's", k, label)
		}
	}
	out := make(map[string]string, len(labels)+1)
	maps.Copy(out, labels)
	out[OwnerLabel] = owner
	return out, nil
}

// clone is a copy of c whose slices and map are its own, so the copy and c
// change apart.
func (c Config) clone() Config {
	c.Env = slices.Clone(c.Env)
	c.SecretEnv = slices.Clone(c.SecretEnv)
	c.Mounts = slices.Clone(c.Mounts)
	c.Tmpfs = slices.Clone(c.Tmpfs)
	c.Network.Hosts = slices.Clone(c.Network.Hosts)
	c.ServiceNames = slices.Clone(c.ServiceNames)
	c.Labels = maps.Clone(c.Labels)
	if c.Group != nil {
		g := *c.Group
		c.Group = &g
	}
	return c
}

// Container is a container this process holds: made by New, and ended by
// Close. It holds the container's lock until Close, so no other process can
// use the name meanwhile.
type Container struct {
	cfg      Config
	docker   Docker
	id       string
	image    string  // the content id of the image the container runs
	host     string  // the remote docker endpoint's host name, or ""
	egress   *egress // a network allow's sidecar, or nil
	lockFile string  // the path of the container's lock file
	owner    string  // the owner id, for the services the place has
	lockDir  string  // the lock directory, which holds the lock of the groups
	group    string  // the network of the group the container is in, or ""

	mu     sync.Mutex
	lock   *os.File // nil once released
	closed bool
}

// dockerEndpoint is the docker endpoint the CLI uses, as docker context inspect
// reports it: DOCKER_HOST's when that is set, the current context's otherwise.
func dockerEndpoint(ctx context.Context, d Docker) (string, error) {
	out, err := dockerOutput(ctx, d, []string{"context", "inspect", "--format", "{{.Endpoints.docker.Host}}"}, nil)
	if err != nil {
		return "", fmt.Errorf("container: the docker endpoint: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// CheckLocalEndpoint refuses a docker d runs commands against when that endpoint
// is not this machine's socket (or named pipe). A caller whose mounts are host
// paths needs one: a remote docker would mount its own paths, not these. It
// reads the endpoint as New does, through docker context inspect, and the
// error does not name the endpoint, which may carry a host the person keeps
// private.
func CheckLocalEndpoint(ctx context.Context, d Docker) error {
	endpoint, err := dockerEndpoint(ctx, d)
	if err != nil {
		return err
	}
	if strings.HasPrefix(endpoint, "unix://") || strings.HasPrefix(endpoint, "npipe://") {
		return nil
	}
	return errors.New("container: the docker endpoint is not this machine's socket; host paths are mounted only through a local docker")
}

// checkEndpoint refuses a configuration with a bind mount when the endpoint is
// not this machine's socket: a bind's source is checked on this machine, and a
// remote docker would mount its own paths. Volumes are fine on any endpoint.
// A network allow's sidecar is mounted the same way (its program and rules),
// so it is refused on a remote endpoint too.
//
// A local endpoint's socket is refused as a bind source, or inside one, as the
// usual sockets are: a docker context may name a socket of its own, such as
// one under ~/.docker, which Validate does not know of.
func checkEndpoint(cfg Config, endpoint string) error {
	if sock, ok := strings.CutPrefix(endpoint, "unix://"); ok {
		socks := []string{path.Clean(sock)}
		if r, err := filepath.EvalSymlinks(sock); err == nil {
			socks = append(socks, r)
		}
		for _, m := range cfg.Mounts {
			if m.Volume {
				continue
			}
			for _, s := range socks {
				if within(s, m.Source) {
					return fmt.Errorf("container: bind source %s holds the docker endpoint's socket %s", m.Source, s)
				}
			}
		}
		return nil
	}
	if strings.HasPrefix(endpoint, "npipe://") {
		return nil
	}
	if cfg.Network.Mode == NetworkAllow {
		return errors.New("container: a network allow's sidecar mounts this machine's proxy program and rules, and a remote docker would mount its own paths; use a local docker")
	}
	for _, m := range cfg.Mounts {
		if !m.Volume {
			return errors.New("container: bind sources are checked on this machine, and a remote docker would mount its own paths; use volumes, or a local docker")
		}
	}
	return nil
}

// checkBinds refuses a writable bind mount that could hold the egress proxy's
// own files. The lock directory holds a network allow's sidecar rules, which the
// proxy reads again whenever they change, and the owner ID; a writable bind of
// it, of a directory that holds it, or of one inside it, could rewrite the
// rules, so it is refused. The same goes for DefaultLockDir, when it resolves,
// beside the lock directory in use: a lock directory a later caller takes by
// default holds the same files. When the configuration has a proxy, a writable
// bind of a directory that holds the proxy's program could replace the program
// the sidecar runs, so that is refused too. A read-only bind and a volume cannot
// hold either. The lock directories are resolved, as the bind sources are; the
// lock directory in use exists, since it is made before the check.
//
// The proxy's program must lie outside anything any box can write, which this
// check cannot see: it knows only this configuration's Proxy. A box with network
// none that could overwrite the program would have it run by the next sidecar.
func checkBinds(cfg Config, lockDir string) error {
	locks, err := lockRoots(lockDir)
	if err != nil {
		return err
	}
	var program string
	if cfg.Proxy != nil {
		if program, err = cfg.Proxy.binary(); err != nil {
			return err
		}
	}
	for _, m := range cfg.Mounts {
		if m.Volume || m.ReadOnly {
			continue
		}
		src, err := m.source()
		if err != nil {
			return err
		}
		if l := overlappingLock(src, locks); l != "" {
			return fmt.Errorf("container: writable bind of %s overlaps the lock directory %s, where the egress proxy's rules and owner ID are kept: the box could rewrite the proxy's rules; mount %s read-only or choose another source", src, l, src)
		}
		if program != "" && within(program, src) {
			return fmt.Errorf("container: writable bind of %s holds the egress proxy's program %s: the box could replace the program the proxy runs; mount %s read-only or choose another source", src, program, src)
		}
	}
	return nil
}

// CheckSource is the check a bind mount's source gets, for a host path a caller
// mounts by other means, such as the lower directory of an overlay volume. It
// refuses what a bind source is refused: a path that is not absolute, does not
// exist, or is a link or goes through one, and a path refusedSource refuses (the
// root, the user's home directory or one holding it, a system tree, a docker
// socket). It also refuses a path that equals, holds or lies under the lock
// directory lockDir, or the default lock directory, where the egress proxy's
// rules and owner ID are kept, even for a read-only use: the lock directory
// reaches no caller's mount at all. It returns nil for an allowed path. lockDir
// must exist, as it does when New makes its lock directory. The check reads the
// host only, so ctx is not used; it is there so a caller passes the context it
// runs under.
func CheckSource(ctx context.Context, path, lockDir string) error {
	src, err := resolveSource(path)
	if err != nil {
		return err
	}
	locks, err := lockRoots(lockDir)
	if err != nil {
		return err
	}
	if l := overlappingLock(src, locks); l != "" {
		return fmt.Errorf("container: %s overlaps the lock directory %s, where the egress proxy's rules and owner ID are kept: a box could rewrite the proxy's rules; choose another source", src, l)
	}
	return nil
}

// lockRoots are the resolved lock directories a bind source must stay clear of:
// lockDir, resolved as the bind sources are, and the default lock directory
// beside it when that resolves to another directory. A default lock directory
// that is not made yet is resolved through its existing ancestor (resolvedAncestor).
func lockRoots(lockDir string) ([]string, error) {
	lock, err := filepath.EvalSymlinks(lockDir)
	if err != nil {
		return nil, fmt.Errorf("container: the lock directory %s: %w", lockDir, err)
	}
	locks := []string{lock}
	if def, err := DefaultLockDir(); err == nil {
		if r := resolvedAncestor(def); r != "" && r != lock {
			locks = append(locks, r)
		}
	}
	return locks, nil
}

// overlappingLock is the directory in locks that src equals, holds or lies
// under, or "" when none does.
func overlappingLock(src string, locks []string) string {
	for _, l := range locks {
		if within(l, src) || within(src, l) {
			return l
		}
	}
	return ""
}

// resolvedAncestor is p with its longest existing ancestor resolved through
// its links and the rest joined back on, so a directory not made yet is
// still compared by where it would be: a writable bind of its future parent
// would hold it once it is made. It is "" when p is not absolute.
func resolvedAncestor(p string) string {
	if !filepath.IsAbs(p) {
		return ""
	}
	p = filepath.Clean(p)
	rest := ""
	for dir := p; ; dir = filepath.Dir(dir) {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		if dir == filepath.Dir(dir) {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// New makes the container cfg describes and waits until it runs. It takes the
// container's lock first, and refuses with ErrLocked when another open file
// holds it. It refuses a container of the name that this package did not make,
// one another owner made, and one this owner made (remove that with Remove
// first). It refuses a name that starts with the prefix one-shot runs are
// given, or the prefix fetches are given, which both are reserved for them. It
// reads the docker endpoint once, and refuses a bind mount when the endpoint is
// remote (see checkEndpoint). Every container New makes carries OwnerLabel. A
// container New makes is removed again when it does not start, and only when
// this owner made it. The lock is released by Close, or when New fails. A
// network allow's egress sidecar and network are started before the container
// and ended with it (startEgress). An entry of cfg.Env whose name
// cfg.SecretEnv lists is given to docker in its environment, never in the
// command line, which needs a Docker that is an EnvDocker (the CLI is): any
// other is refused before anything is made.
func New(ctx context.Context, cfg Config, opts ...Option) (*Container, error) {
	return newContainer(ctx, cfg, opts, false)
}

// newContainer is New, with allowFetch: a name with the fetch prefix is then
// let through, for FetchRunner, whose containers are named with it. A name with
// the one-shot run prefix is refused either way.
func newContainer(ctx context.Context, cfg Config, opts []Option, allowFetch bool) (*Container, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(cfg.Name, runPrefix) || strings.HasPrefix(cfg.Name, procPrefix) || (strings.HasPrefix(cfg.Name, fetchPrefix) && !allowFetch) {
		return nil, fmt.Errorf("container: the name prefixes %q, %q and %q are reserved for one-shot runs, fetches and a starter's processes; choose another name", runPrefix, fetchPrefix, procPrefix)
	}
	o := newOptions(opts)
	// A secret needs a Docker that carries it: refused before any docker call,
	// the lock, the sidecar or the container.
	if err := cfg.checkEnvDocker(o.docker, cfg.Env); err != nil {
		return nil, err
	}
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	// A reserved label is refused before anything is made.
	if _, err := withOwner(cfg.Labels, owner); err != nil {
		return nil, err
	}
	endpoint, err := dockerEndpoint(ctx, o.docker)
	if err != nil {
		return nil, err
	}
	if err := checkEndpoint(cfg, endpoint); err != nil {
		return nil, err
	}
	if err := checkBinds(cfg, dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("container: lock directory: %w", err)
	}
	lf := lockPath(dir, cfg.Name)
	f, err := tryLock(lf, true)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("container: %q is held by another process (its lock is %s): %w", cfg.Name, lf, ErrLocked)
		}
		return nil, fmt.Errorf("container: lock %q: %w", cfg.Name, err)
	}
	c := &Container{cfg: cfg.clone(), docker: o.docker, lock: f, host: dockerHostName(endpoint), lockFile: lf, owner: owner, lockDir: dir}
	// The name is checked under its lock and before any sidecar is made, so a
	// refused name makes no egress call.
	if err := checkName(ctx, o.docker, cfg.Name, owner); err != nil {
		c.release()
		return nil, err
	}
	if cfg.Network.Mode == NetworkAllow {
		// The sidecar runs first: the container is given its address.
		if c.egress, err = startEgress(ctx, o.docker, cfg, owner, dir); err != nil {
			c.release()
			return nil, err
		}
	}
	if gone, err := c.start(ctx, owner); err != nil {
		serr := errors.Join(c.egress.stop(), leaveGroup(ctx, c.docker, c.lockDir, c.owner, c.group))
		// A fetch's lock file goes with its failed start when its container
		// and egress were removed; otherwise it stays for Sweep.
		var lerr error
		if gone && serr == nil && strings.HasPrefix(cfg.Name, fetchPrefix) {
			if lerr = os.Remove(lf); errors.Is(lerr, fs.ErrNotExist) {
				lerr = nil
			}
		}
		c.release()
		return nil, errors.Join(err, serr, lerr)
	}
	return c, nil
}

// checkName refuses a name that docker already holds with a container: one
// this package did not make, one another owner made, and one this owner made
// (Remove ends that one). New calls it under the name's lock, before a sidecar
// is made.
func checkName(ctx context.Context, d Docker, name, owner string) error {
	have, err := findNamed(ctx, d, name)
	if err != nil || have == nil {
		return err
	}
	switch {
	case !have.labelled:
		return fmt.Errorf("container: %q is a container this package did not make; choose another name", name)
	case have.owner != owner:
		return fmt.Errorf("container: %q is a container of another owner; choose another name", name)
	default:
		return fmt.Errorf("container: %q is a container this package made; remove it with Remove first", name)
	}
}

// start makes the container, which checkName has found the name free for, and
// waits until it runs. The container carries the owner label beside the
// configuration's labels. When it fails, start removes what the failed run left
// under the name, and gone reports whether that removal succeeded (true when
// nothing was left): a caller removes the name's lock file only then.
func (c *Container) start(ctx context.Context, owner string) (gone bool, err error) {
	name := c.cfg.Name
	labels, err := withOwner(c.cfg.Labels, owner)
	if err != nil {
		return true, err
	}
	// Only the names: Attach reads them back, so that container's Exec names a
	// secret as New's does. Set when empty too, over the image's own label.
	labels[SecretEnvLabel] = secretEnvLabel(c.cfg.SecretEnv)
	if c.cfg.ServiceNetwork {
		labels[serviceNetworkLabel] = "1"
	}
	if g := c.cfg.Group; g != nil {
		maps.Copy(labels, g.labels())
	}
	run := c.cfg
	run.Labels = labels
	var via netip.AddrPort
	if c.egress != nil {
		via = c.egress.addr
	}
	runArgs, denv, err := run.checkedRunArgs(via)
	if err != nil {
		return true, err
	}
	joined := func() {}
	if g := c.cfg.Group; g != nil {
		c.group = g.Network
		if joined, err = joinGroup(ctx, c.docker, c.lockDir, owner, c.cfg); err != nil {
			return true, err
		}
	}
	out, err := dockerOutputEnv(ctx, c.docker, denv, runArgs, nil)
	joined()
	if err != nil {
		// The failed run may have left a container under the name. Only one
		// this owner made is removed, and by its id.
		return removeOwnNamed(c.docker, name, owner) == nil, err
	}
	c.id = strings.TrimSpace(string(out))
	if err := waitRunning(ctx, c.docker, name); err != nil {
		return removeNamed(c.docker, name) == nil, err
	}
	if c.cfg.ServiceNetwork && c.cfg.Network.Mode == NetworkAllow {
		// An allow place stays on its own network, whose gateway the proxy is on,
		// and is also on the services' network, which has no route out.
		if _, err := dockerOutput(ctx, c.docker, []string{"network", "connect", ServiceNetworkName(name), c.id}, nil); err != nil {
			return removeNamed(c.docker, name) == nil, fmt.Errorf("container: joining %q to its services' network: %w", name, err)
		}
	}
	// The image the container runs, by its content id: a tag can move on
	// after the container was made from it.
	img, err := dockerOutput(ctx, c.docker, []string{"inspect", "--format", "{{.Image}}", c.id}, nil)
	if err == nil {
		c.image, err = contentID(img)
	}
	if err != nil {
		return removeNamed(c.docker, name) == nil, fmt.Errorf("container: the image of %q: %w", name, err)
	}
	return true, nil
}

// Descriptor says what the session records of the container: kind
// container, ref the content id of the image it runs, instance the
// container's id, new with every New, root its WorkDir, and host the docker
// endpoint's host name when the endpoint New read is a remote one (its host
// name alone, never its user or path).
func (c *Container) Descriptor() workspace.Descriptor {
	return workspace.Descriptor{
		Kind:     workspace.KindContainer,
		Ref:      c.image,
		Instance: c.id,
		Root:     c.cfg.WorkDir,
		Host:     c.host,
	}
}

// dockerHostName is the host name of a docker endpoint that is remote (tcp,
// ssh, http, https), or "" for a local socket or none.
func dockerHostName(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.Scheme == "unix" || u.Scheme == "npipe" {
		return ""
	}
	return u.Hostname()
}

// removeNamed removes the container of name with docker rm -f -v, on a context
// of its own (removeWait), so a cancelled context cannot stop it. A container
// already gone is removed.
func removeNamed(d Docker, name string) error {
	rctx, cancel := context.WithTimeout(context.Background(), removeWait)
	defer cancel()
	_, err := dockerOutput(rctx, d, []string{"rm", "-f", "-v", name}, nil)
	if err != nil && !noSuchContainer(err) {
		return err
	}
	return nil
}

// removeOwnNamed removes the container docker lists under name by its id, when
// it carries owner. Another owner's container of the name, or none, is left
// alone. It runs on a context of its own (removeWait), as removeNamed does.
func removeOwnNamed(d Docker, name, owner string) error {
	rctx, cancel := context.WithTimeout(context.Background(), removeWait)
	defer cancel()
	have, err := findNamed(rctx, d, name)
	if err != nil || have == nil || have.owner != owner {
		return err
	}
	_, err = dockerOutput(rctx, d, []string{"rm", "-f", "-v", have.id}, nil)
	if err != nil && !noSuchContainer(err) {
		return err
	}
	return nil
}

// waitRunning polls docker until the container name runs, for up to startWait.
// A container that exits on the way is an error at once.
func waitRunning(ctx context.Context, d Docker, name string) error {
	deadline := time.Now().Add(startWait)
	for {
		out, err := dockerOutput(ctx, d, []string{"inspect", "-f", "{{.State.Running}} {{.State.Status}}", name}, nil)
		if err != nil {
			return err
		}
		switch f := strings.Fields(string(out)); {
		case len(f) == 2 && f[0] == "true":
			return nil
		case len(f) == 2 && (f[1] == "exited" || f[1] == "dead"):
			return fmt.Errorf("container: %q stopped on start (%s)", name, f[1])
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container: %q did not run within %s", name, startWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// ID is the container's full id, as docker gives it.
func (c *Container) ID() string { return c.id }

// Name is the container's name.
func (c *Container) Name() string { return c.cfg.Name }

// Config is a copy of the configuration the container was made from; a caller
// may change it.
func (c *Container) Config() Config { return c.cfg.clone() }

// ExecArgv is the command line Config.ExecArgv gives for the container, and
// its error. It names the container by its id: after a Remove, the name may
// belong to another container.
func (c *Container) ExecArgv(argv, env []string, dir string) ([]string, error) {
	cfg := c.cfg
	cfg.Name = c.id
	return cfg.ExecArgv(argv, env, dir)
}

// execArgv is ExecArgv with the docker environment the command needs besides:
// the NAME=value entries of env whose names the configuration's SecretEnv
// lists, which the command line names as -e NAME alone. ExecStream uses it.
func (c *Container) execArgv(argv, env []string, dir string) (args, denv []string, err error) {
	cfg := c.cfg
	cfg.Name = c.id
	return cfg.execArgv(argv, env, dir, true)
}

// Exec runs argv in the container as one process, with env added to its
// environment and dir as its directory (the work directory when empty),
// feeding it stdin when stdin is not nil. It returns what the command wrote
// to standard output and standard error (each bounded at MaxOutput, with a
// marker line when cut) and the command's exit code, which is docker's: an exit code
// is not an error. The error is for a command that did not run to an exit
// (docker failed, the context ended, or the container is closed). A command a
// caller starts that keeps running after argv exits is ended at Close.
// Cancelling ctx ends only the docker client: the command keeps running in the
// container until Close removes it. An env entry whose name the configuration's
// SecretEnv lists is given to docker in its environment, never in the command
// line, which needs a Docker that is an EnvDocker: any other is an error, and
// the command is not run.
func (c *Container) Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) (stdout, stderr []byte, exit int, err error) {
	var so, se capture
	exit, err = c.ExecStream(ctx, argv, env, dir, stdin, &so, &se)
	return so.bytes(), se.bytes(), exit, err
}

// ExecStream is Exec with the command's standard output and standard error
// written to stdout and stderr as it prints them, nothing kept, so a caller
// may stream a large output. The exit code and the error are Exec's. The two
// are two writers with no order between them, and one writer given as both
// gets them as docker reads them, apart, not in the order written: pass
// JoinOutput(argv) for that.
func (c *Container) ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := c.checkOpen(); err != nil {
		return -1, err
	}
	// The command line starts with "docker", which the Docker seam does not
	// take. A secret's value is in denv, which only an EnvDocker carries.
	full, denv, err := c.execArgv(argv, env, dir)
	if err != nil {
		return -1, err
	}
	return runEnv(ctx, c.docker, denv, full[1:], stdin, stdout, stderr)
}

// Close ends the container with docker rm -f -v, by its id, then its egress
// sidecar and network (a network allow's), and releases the lock. A container
// that is already gone counts as ended. When docker fails, Close keeps the
// container's lock and returns the error, so a later Close can try again.
// Close after a successful Close does nothing.
func (c *Container) Close(ctx context.Context) error {
	return c.closeWith(ctx, false)
}

// closeWith is Close. With forget, a clean end also removes the container's
// lock file, under the lock (as a one-shot run's end does), so the name leaves
// nothing behind. The file goes only once the container and its egress are
// gone; a failed end keeps the lock as Close does.
func (c *Container) closeWith(ctx context.Context, forget bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if _, err := dockerOutput(ctx, c.docker, []string{"rm", "-f", "-v", c.id}, nil); err != nil && !noSuchContainer(err) {
		return err
	}
	if err := c.egress.stop(); err != nil {
		return err
	}
	if c.cfg.ServiceNetwork {
		if err := removeServicesOf(ctx, c.docker, c.cfg.Name, c.owner); err != nil {
			return err
		}
	}
	if err := leaveGroup(ctx, c.docker, c.lockDir, c.owner, c.group); err != nil {
		return err
	}
	c.closed = true
	if !forget {
		return c.releaseLocked()
	}
	err := os.Remove(c.lockFile)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return errors.Join(err, c.releaseLocked())
}

// Stop stops the container with docker stop, by its id, and releases its lock,
// without removing it: its writable layer, its volumes and its egress sidecar stay.
// Attach with WithStart takes it back and starts it again, from any process.
// The container's tmpfs mounts do not survive a stop, and it leaves its group: started
// again, it is in none (LeaveGroup). Stop of a closed or already
// stopped container does nothing; when docker fails, the container keeps its lock
// and a later Stop or Close can try again.
func (c *Container) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if _, err := dockerOutput(ctx, c.docker, []string{"stop", "-t", "10", c.id}, nil); err != nil && !noSuchContainer(err) {
		return err
	}
	if err := detachGroup(ctx, c.docker, c.lockDir, c.owner, c.id, c.group); err != nil {
		return err
	}
	c.closed = true
	return c.releaseLocked()
}

// abandon gives up c for a caller with no later Close, after a failed end: it
// releases the lock and removes nothing, so the container, its egress and the
// lock file stay for Sweep to find. c is closed for every later call.
func (c *Container) abandon() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.releaseLocked()
}

// checkOpen is an error once Close has ended the container.
func (c *Container) checkOpen() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("container: %q is closed", c.cfg.Name)
	}
	return nil
}

// release gives back the lock, for a New that failed.
func (c *Container) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.releaseLocked()
}

func (c *Container) releaseLocked() error {
	if c.lock == nil {
		return nil
	}
	err := unlock(c.lock)
	c.lock = nil
	return err
}

// Run runs argv once in a fresh container of cfg's image and configuration,
// removed when argv ends, and returns what it wrote (bounded, as Exec's is)
// and its exit code. The container gets a random name of its own (cfg.Name
// is ignored), so runs do not collide, and it carries OwnerLabel. Its name's
// lock is held for the run; see RunStream for a run whose output is streamed.
// A secret of cfg (SecretEnv) is carried as New carries it.
func Run(ctx context.Context, cfg Config, argv []string, stdin io.Reader, opts ...Option) (stdout, stderr []byte, exit int, err error) {
	var so, se capture
	exit, err = RunStream(ctx, cfg, argv, stdin, &so, &se, opts...)
	return so.bytes(), se.bytes(), exit, err
}

// RunStream is Run with the command's standard output and standard error
// written to stdout and stderr as it prints them, nothing kept. There is no
// order between the two, even where one writer is given as both: pass
// JoinOutput(argv), in an image with a /bin/sh, for the order written. The
// run's name is locked in the lock directory for the run's duration. A run
// that ends on its own with exit code 0 removes its lock file, since --rm has removed its
// container. Any other end (a non-zero exit code, a docker run that failed,
// or a cancelled context) removes the container by its name with docker rm
// -f -v, on a context of its own (removeWait): the docker run alone may leave
// the container running, and the code does not say it is gone. The lock file
// goes once that removal succeeds, a container already gone counting as
// removed; one that cannot be removed keeps its lock file, free, so Sweep
// finds it. An allow network's sidecar is started for the run and ended after
// it, and the lock file goes only when the container and the sidecar were both
// removed.
func RunStream(ctx context.Context, cfg Config, argv []string, stdin io.Reader, stdout, stderr io.Writer, opts ...Option) (int, error) {
	name, err := randomName(runPrefix)
	if err != nil {
		return -1, err
	}
	if cfg.Group != nil {
		return -1, errors.New("container: a one-shot run joins no group")
	}
	o := newOptions(opts)
	// A secret needs a Docker that carries it: refused before any docker call,
	// the lock or the sidecar.
	if err := cfg.checkEnvDocker(o.docker, cfg.Env); err != nil {
		return -1, err
	}
	dir, owner, err := o.scope()
	if err != nil {
		return -1, err
	}
	labels, err := withOwner(cfg.Labels, owner)
	if err != nil {
		return -1, err
	}
	cfg.Name = name
	// The run is checked before anything is made. An allow run's arguments need
	// its sidecar's address, which is known only once the sidecar runs, so they
	// are checked here with a stand-in address and made after it.
	if _, _, err = cfg.checkedOneShotArgs(anyProxyAddr, argv); err != nil {
		return -1, err
	}
	endpoint, err := dockerEndpoint(ctx, o.docker)
	if err != nil {
		return -1, err
	}
	if err := checkEndpoint(cfg, endpoint); err != nil {
		return -1, err
	}
	if err := checkBinds(cfg, dir); err != nil {
		return -1, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return -1, fmt.Errorf("container: lock directory: %w", err)
	}
	f, err := tryLock(lockPath(dir, name), true)
	if err != nil {
		return -1, fmt.Errorf("container: lock %q: %w", name, err)
	}
	d := o.docker
	// An allow run's sidecar is started under the run's lock, and it takes the
	// configuration without the owner label, which startEgress adds itself.
	var eg *egress
	if cfg.Network.Mode == NetworkAllow {
		if eg, err = startEgress(ctx, d, cfg, owner, dir); err != nil {
			return -1, errors.Join(err, endRun(dir, name, f, !errors.Is(err, errEgressKept)))
		}
	}
	cfg.Labels = labels
	via := anyProxyAddr
	if eg != nil {
		via = eg.addr
	}
	oneShot, denv, err := cfg.checkedOneShotArgs(via, argv)
	if err != nil {
		serr := eg.stop()
		return -1, errors.Join(err, serr, endRun(dir, name, f, serr == nil))
	}
	exit, err := runEnv(ctx, d, denv, oneShot, stdin, stdout, stderr)
	// A run that ended on its own with exit 0 was removed by --rm. Any other
	// end may leave the container running, so it is removed by name on a
	// context of its own.
	gone := err == nil && exit == 0 && ctx.Err() == nil
	if !gone {
		removeErr := removeNamed(d, name)
		gone = removeErr == nil
		if err != nil && ctx.Err() != nil {
			exit, err = -1, ctx.Err()
		}
		if removeErr != nil {
			exit = -1
			err = errors.Join(err, fmt.Errorf("container: removing %q: %w", name, removeErr))
		}
	}
	// The sidecar goes whatever happened to the run, after the container.
	egErr := eg.stop()
	return exit, errors.Join(err, egErr, endRun(dir, name, f, gone && egErr == nil))
}

// endRun gives back a run's lock. When its container is gone (gone), the lock
// file goes first; otherwise the file stays, free, for Sweep.
func endRun(dir, name string, f *os.File, gone bool) error {
	var err error
	if gone {
		if err = os.Remove(lockPath(dir, name)); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	return errors.Join(err, unlock(f))
}

// Info is a container this package made, as List finds it.
type Info struct {
	Name    string
	ID      string
	Running bool
	Labels  map[string]string
	// Owner is the owner label the container carries.
	Owner string
	// Locked says the container's owner is this lock directory's, its lock
	// file is in the directory, and a lock on it is held now (by a New, a Run
	// or a Remove under way, or by a live process). It is false when no lock
	// file is there.
	Locked bool
}

// List is the containers carrying this package's label, running or not, each
// with its owner. It reports boxes only: an egress sidecar carries the label
// too, and List skips it (see listSidecars). A container that is gone by the
// time docker inspects it (a one-shot run that ended) is skipped, not an error.
// The lock probe takes a lock for an instant, so a New or a Remove at the same
// moment may see ErrLocked.
func List(ctx context.Context, opts ...Option) ([]Info, error) {
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	out, err := dockerOutput(ctx, o.docker, []string{"ps", "-a", "--no-trunc", "--filter", "label=" + label + "=1", "--format", "{{.ID}}"}, nil)
	if err != nil {
		return nil, err
	}
	var infos []Info
	for _, id := range lines(out) {
		in, err := inspect(ctx, o.docker, id)
		if err != nil {
			if noSuchContainer(err) {
				continue
			}
			return nil, err
		}
		if _, ok := in.Labels[proxyLabel]; ok {
			continue
		}
		in.Owner = in.Labels[OwnerLabel]
		if in.Owner == owner {
			if in.Locked, err = held(dir, in.Name); err != nil {
				return nil, err
			}
		}
		infos = append(infos, in)
	}
	return infos, nil
}

// inspectFormat is the docker inspect format inspect reads a container with.
const inspectFormat = `{{.Name}}` + "\t" + `{{.Id}}` + "\t" + `{{.State.Running}}` + "\t" + `{{json .Config.Labels}}`

// inspect is the container of id as docker inspects it, without its owner or
// its lock.
func inspect(ctx context.Context, d Docker, id string) (Info, error) {
	out, err := dockerOutput(ctx, d, []string{"inspect", "--type", "container", "-f", inspectFormat, id}, nil)
	if err != nil {
		return Info{}, err
	}
	rs := rows(out)
	if len(rs) != 1 {
		return Info{}, fmt.Errorf("container: docker inspect of %s gave %d rows", id, len(rs))
	}
	f := strings.SplitN(rs[0], "\t", 4)
	if len(f) != 4 {
		return Info{}, fmt.Errorf("container: docker inspect gave %q", rs[0])
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(f[3]), &labels); err != nil {
		return Info{}, fmt.Errorf("container: labels of %s: %w", f[0], err)
	}
	return Info{Name: strings.TrimPrefix(f[0], "/"), ID: f[1], Running: f[2] == "true", Labels: labels}, nil
}

// held reports whether a lock on the lock file of name in dir is held now. It
// tries without waiting and gives back what it takes at once. No lock file is
// not held.
func held(dir, name string) (bool, error) {
	f, err := tryLock(lockPath(dir, name), false)
	switch {
	case errors.Is(err, ErrLocked):
		return true, nil
	case err != nil:
		return false, err
	case f == nil:
		return false, nil
	}
	return false, unlock(f)
}

// Remove ends and removes the container of name with docker rm -f -v, by its
// id, then the egress its box left (its sidecar and network, and their rules;
// see stopEgressOf). It refuses a container of that name this package did not
// make, and one another owner made. It takes the name's lock without waiting:
// when another open file holds it, Remove removes nothing and returns
// ErrLocked. A name whose container is gone still has its egress removed, if
// a crashed New or Run left some. A one-shot run's or fetch's lock file goes
// too, once its container and egress are gone; a named box's stays.
func Remove(ctx context.Context, name string, opts ...Option) error {
	// The name is checked before anything is looked up or locked: a name docker
	// would not take is no container's, and its lock file would be a path.
	if err := nameError(name); err != nil {
		return err
	}
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return err
	}
	have, err := findNamed(ctx, o.docker, name)
	if err != nil {
		return err
	}
	if have != nil {
		switch {
		case !have.labelled:
			return fmt.Errorf("container: %q is a container this package did not make; not removed", name)
		case have.owner != owner:
			return fmt.Errorf("container: %q is a container of another owner; not removed", name)
		}
	}
	f, err := tryLock(lockPath(dir, name), true)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			return fmt.Errorf("container: %q is held by another process (its lock is %s): %w", name, lockPath(dir, name), ErrLocked)
		}
		return fmt.Errorf("container: lock %q: %w", name, err)
	}
	defer unlock(f)
	// Whether the place has services, and its group, are read from its labels before it is removed.
	hasServices, group := false, ""
	if have != nil {
		if info, ierr := inspect(ctx, o.docker, have.id); ierr == nil {
			hasServices, group = info.Labels[serviceNetworkLabel] == "1", info.Labels[groupLabel]
		}
	}
	if have != nil {
		_, err = dockerOutput(ctx, o.docker, []string{"rm", "-f", "-v", have.id}, nil)
		if err != nil && !noSuchContainer(err) {
			return err
		}
	}
	// The egress goes under the same lock, after the container.
	if err := stopEgressOf(ctx, o.docker, name, owner, dir); err != nil {
		return err
	}
	if hasServices {
		if err := removeServicesOf(ctx, o.docker, name, owner); err != nil {
			return err
		}
	}
	if err := leaveGroup(ctx, o.docker, dir, owner, group); err != nil {
		return err
	}
	// A one-shot's lock file goes with its container and egress, under the
	// lock, as Sweep removes it; a named box's stays.
	if oneShotName(name) {
		if err := os.Remove(lockPath(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("container: removing the lock of %q: %w", name, err)
		}
	}
	return nil
}

// Sweep ends and removes the containers this package made that carry every
// one of labels and whose owner is this lock directory's, when no open file
// holds their lock: a container whose owner is gone leaves its lock file
// free. A container with no lock file was not made by New or Run in this
// directory and is left alone, and so is one whose lock is held, which belongs
// to a live process. Once a container's lock is taken, the name must still
// hold the same container; one that moved on since the listing is left alone.
// Before a container is removed, recover runs with its name, holding its lock
// (nil recovers nothing), and the container is removed only when recover
// returns nil; a recover error is joined into the result and the container is
// left. recover is not run for a one-shot run's or a fetch's container, which
// keeps no work to take back, and its lock file goes with it. labels must not be empty: an
// empty set would sweep every container this package made. Sweep returns the
// names it removed.
//
// Each removed box's egress goes with it, its sidecar and network and rules
// (stopEgressOf), under the box's lock. Sweep also ends the egress a crashed
// box left with no container here (sweepEgress): its sidecar or network, under
// its free lock, which names no box Sweep returns.
func Sweep(ctx context.Context, labels map[string]string, recover func(ctx context.Context, name string) error, opts ...Option) ([]string, error) {
	if len(labels) == 0 {
		return nil, errors.New("container: Sweep needs labels; an empty set would sweep every container this package made")
	}
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	infos, err := List(ctx, opts...)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, in := range infos {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if in.Owner != owner || !carries(in.Labels, labels) {
			continue
		}
		f, err := tryLock(lockPath(dir, in.Name), false)
		if errors.Is(err, ErrLocked) || (err == nil && f == nil) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		done, err := sweepOne(ctx, o.docker, dir, owner, f, in, recover)
		if done {
			removed = append(removed, in.Name)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if ctx.Err() == nil {
		errs = append(errs, sweepEgress(ctx, o.docker, dir, owner, labels, removed)...)
		_, serr := sweepServices(ctx, labels, opts)
		errs = append(errs, serr, sweepGroups(ctx, o.docker, dir, owner))
	}
	return removed, errors.Join(errs...)
}

// sweepOne ends the container in, whose name f holds the lock of, and reports
// whether it removed the container. Under the lock it first checks that the
// name still holds in's container: when the name holds none or another, the
// container is left and nothing runs. Then recover runs first (not for a
// one-shot run's or fetch's container), then docker rm -f -v by its id, then the
// egress its box left (stopEgressOf), then the lock file of a one-shot run's
// or fetch's container, which stays when its egress could not be removed: the next sweep
// finds the egress with no container and ends it. The lock is released before
// it returns.
func sweepOne(ctx context.Context, d Docker, dir, owner string, f *os.File, in Info, recover func(context.Context, string) error) (done bool, err error) {
	defer func() { err = errors.Join(err, unlock(f)) }()
	cur, err := findNamed(ctx, d, in.Name)
	if err != nil || cur == nil || cur.id != in.ID {
		return false, err
	}
	oneShot := oneShotName(in.Name)
	if recover != nil && !oneShot {
		if rerr := recover(ctx, in.Name); rerr != nil {
			return false, fmt.Errorf("container: recovering %q: %w", in.Name, rerr)
		}
	}
	if _, rerr := dockerOutput(ctx, d, []string{"rm", "-f", "-v", in.ID}, nil); rerr != nil && !noSuchContainer(rerr) {
		return false, fmt.Errorf("container: removing %q: %w", in.Name, rerr)
	}
	if serr := stopEgressOf(ctx, d, in.Name, owner, dir); serr != nil {
		return true, serr
	}
	if in.Labels[serviceNetworkLabel] == "1" {
		if serr := removeServicesOf(ctx, d, in.Name, owner); serr != nil {
			return true, serr
		}
	}
	if oneShot {
		if rerr := os.Remove(lockPath(dir, in.Name)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return true, fmt.Errorf("container: removing the lock of %q: %w", in.Name, rerr)
		}
	}
	return true, nil
}

// carries reports whether have holds every key of want with its value.
func carries(have, want map[string]string) bool {
	for k, v := range want {
		if x, ok := have[k]; !ok || x != v {
			return false
		}
	}
	return true
}

// named is the container of a name docker lists, as findNamed reports it.
type named struct {
	id, state, owner string
	labelled         bool
}

// findNamed is the container docker lists under name, or nil when there is
// none. Its names are matched exactly, not by docker's pattern.
func findNamed(ctx context.Context, d Docker, name string) (*named, error) {
	format := `{{.Names}}` + "\t" + `{{.ID}}` + "\t" + `{{.State}}` + "\t" + `{{.Label "` + label + `"}}` + "\t" + `{{.Label "` + OwnerLabel + `"}}`
	out, err := dockerOutput(ctx, d, []string{"ps", "-a", "--no-trunc", "--filter", "name=^" + name + "$", "--format", format}, nil)
	if err != nil {
		return nil, err
	}
	for _, line := range rows(out) {
		f := strings.Split(line, "\t")
		if len(f) == 5 && f[0] == name {
			return &named{id: f[1], state: f[2], owner: f[4], labelled: f[3] == "1"}, nil
		}
	}
	return nil, nil
}

// dockerOutput runs docker through d and returns its standard output, kept
// bounded. A command that could not run, or that exited with a non-zero code,
// is an error: a dockerFailure for the code, which carries the last lines of
// its standard error, where the error is.
func dockerOutput(ctx context.Context, d Docker, args []string, stdin io.Reader) ([]byte, error) {
	return dockerOutputEnv(ctx, d, nil, args, stdin)
}

// dockerOutputEnv is dockerOutput with env, NAME=value entries, added to the
// docker process's environment: d must be an EnvDocker then, and any other is
// an error with docker not run. A command made from specArgs passes the env
// it returns.
func dockerOutputEnv(ctx context.Context, d Docker, env, args []string, stdin io.Reader) ([]byte, error) {
	var so, se capture
	exit, err := runEnv(ctx, d, env, args, stdin, &so, &se)
	switch {
	case err != nil:
		return so.bytes(), err
	case exit != 0:
		return so.bytes(), &dockerFailure{sub: subcommand(args), exit: exit, msg: lastLines(se.text(), 5)}
	}
	return so.bytes(), nil
}

// noSuchContainer reports whether docker said the container is not there, in
// any case: "No such container", "No such object" in some versions, and Docker
// 29's "error: no such object: <id>".
func noSuchContainer(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "no such object")
}

// lines is the non-blank lines of out, trimmed.
func lines(out []byte) []string {
	var ls []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			ls = append(ls, line)
		}
	}
	return ls
}

// rows is the non-empty lines of out, each as it is: a row of tab-separated
// fields may end in an empty one, which trimming would drop.
func rows(out []byte) []string {
	var rs []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line = strings.TrimSuffix(line, "\r"); line != "" {
			rs = append(rs, line)
		}
	}
	return rs
}

// randomName is a fresh name for a one-shot run or a starter's process: prefix
// and 16 random hex digits.
func randomName(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("container: a container's name: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
