package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
)

// ErrNotRunning is what Attach returns for a container that is not running, or
// that docker no longer has. A caller such as checkout treats it as gone.
var ErrNotRunning = errors.New("container: not running")

// dockerInspect is docker inspect's JSON for one container: the fields Attach
// reads a container's configuration back from.
type dockerInspect struct {
	Name   string
	Id     string
	Image  string
	State  struct{ Running bool }
	Config struct {
		Image      string
		User       string
		WorkingDir string
		Labels     map[string]string
	}
	HostConfig struct {
		NetworkMode string
		Runtime     string
		NanoCpus    int64
		Memory      int64
		PidsLimit   *int64
	}
	NetworkSettings struct {
		Networks map[string]json.RawMessage
	}
	Mounts []struct {
		Type        string
		Name        string
		Source      string
		Destination string
		RW          bool
	}
}

// Attach takes back the running container id, which a process that made it
// left, so its recovery can end it. With WithStart it also takes back a stopped
// container (see Container.Stop), starting it first. New makes a container and Close ends it;
// Attach gives a *Container for one that already runs, with the same Exec,
// ExecStream and Close. It takes the container's lock first, the lock New holds
// for the container's name, and returns ErrLocked when another open file holds
// it. It refuses a container that is not ours: one with no OwnerLabel, or
// another owner's. It returns ErrNotRunning for a container that is stopped, or
// that docker no longer has. Its configuration is read back from docker inspect
// (see attachedConfig for what is not read back). Config.SecretEnv is read back
// as names from SecretEnvLabel, which New puts on every container it makes,
// empty without SecretEnv, so an attached container's Exec carries those names
// as New's does:
// an env entry of a command with a listed name is passed as -e NAME, its value
// in docker's own environment (the Docker must be an EnvDocker, as for New), and
// never in the command line. The values are not read back, and need not be: the
// container's own environment holds what New gave it, so an Exec whose env has
// no entry of that name passes nothing for it, as an Exec on a container New
// made does. A label that is neither empty nor a list of valid names, each once,
// is an error from Attach. A container made without SecretEnv (or by another
// version that did not label it) has none, and its Exec passes every env entry in the
// command line: give it no secret. Close ends the container and, when it has
// one, its egress sidecar and network, and releases the lock, which stays as
// New's does.
func Attach(ctx context.Context, id string, opts ...Option) (*Container, error) {
	o := newOptions(opts)
	dir, owner, err := o.scope()
	if err != nil {
		return nil, err
	}
	endpoint, err := dockerEndpoint(ctx, o.docker)
	if err != nil {
		return nil, err
	}
	// The name the lock is taken by is read first, and the owner is checked
	// before any lock file is made for a name that is not ours.
	first, err := inspectAttach(ctx, o.docker, id)
	if err != nil {
		return nil, attachErr(id, err)
	}
	if err := checkAttachOwner(first, owner); err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(first.Name, "/")
	lf := lockPath(dir, name)
	f, err := tryLock(lf, true)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("container: %q is held by another process (its lock is %s): %w", name, lf, ErrLocked)
		}
		return nil, fmt.Errorf("container: lock %q: %w", name, err)
	}
	// Under the lock, the container is read again: it may have stopped, gone or
	// been replaced since the first read.
	fail := func(err error) (*Container, error) {
		if uerr := unlock(f); uerr != nil {
			err = errors.Join(err, uerr)
		}
		return nil, err
	}
	in, err := inspectAttach(ctx, o.docker, id)
	if err != nil {
		return fail(attachErr(id, err))
	}
	if strings.TrimPrefix(in.Name, "/") != name {
		return fail(fmt.Errorf("container: %s is no longer %q, so it is not attached", id, name))
	}
	if err := checkAttachOwner(in, owner); err != nil {
		return fail(err)
	}
	if !in.State.Running && o.start {
		if _, err := dockerOutput(ctx, o.docker, []string{"start", in.Id}, nil); err != nil {
			return fail(fmt.Errorf("container: start %q: %w", name, err))
		}
		if in, err = inspectAttach(ctx, o.docker, id); err != nil {
			return fail(attachErr(id, err))
		}
	}
	if !in.State.Running {
		return fail(fmt.Errorf("%w: %q is stopped; Remove ends it", ErrNotRunning, name))
	}
	image, err := contentID([]byte(in.Image))
	if err != nil {
		return fail(fmt.Errorf("container: the image of %q: %w", name, err))
	}
	cfg := attachedConfig(in, name)
	if v := in.Config.Labels[SecretEnvLabel]; v != "" {
		names, err := parseSecretEnvLabel(v)
		if err != nil {
			return fail(fmt.Errorf("container: attaching %q: %w", name, err))
		}
		cfg.SecretEnv = names
	}
	group := in.Config.Labels[groupLabel]
	if _, on := in.NetworkSettings.Networks[group]; !on {
		group = "" // it left its group when it was stopped
	}
	cfg.ServiceNetwork = in.Config.Labels[serviceNetworkLabel] == "1"
	c := &Container{
		owner:    owner,
		cfg:      cfg,
		docker:   o.docker,
		id:       in.Id,
		image:    image,
		host:     dockerHostName(endpoint),
		lockFile: lf,
		lock:     f,
		lockDir:  dir,
		group:    group,
	}
	if cfg.Network.Mode == NetworkAllow {
		// The sidecar and its network are the ones New made for this box, found
		// by the box's name, so Close ends them as New's Close does.
		c.egress = &egress{d: o.docker, cfg: cfg, owner: owner, rulesDir: filepath.Join(dir, name+".proxy"), proxyMade: true, netMade: true}
	}
	return c, nil
}

// inspectAttach is the container of id as docker inspects it.
func inspectAttach(ctx context.Context, d Docker, id string) (*dockerInspect, error) {
	out, err := dockerOutput(ctx, d, []string{"inspect", "--type", "container", "-f", "{{json .}}", id}, nil)
	if err != nil {
		return nil, err
	}
	var in dockerInspect
	if err := json.Unmarshal(out, &in); err != nil {
		return nil, fmt.Errorf("container: docker inspect of %s gave no container: %w", id, err)
	}
	if in.Id == "" {
		return nil, fmt.Errorf("container: docker inspect of %s gave no container id", id)
	}
	return &in, nil
}

// attachErr is err, a failed inspect of the container id, as Attach returns
// it: a container docker no longer has is ErrNotRunning, as a stopped one is.
func attachErr(id string, err error) error {
	if noSuchContainer(err) {
		return fmt.Errorf("%w: no container %s", ErrNotRunning, id)
	}
	return fmt.Errorf("container: inspecting %s: %w", id, err)
}

// checkAttachOwner refuses a container that is not owner's: one with no owner
// label, which this package did not make, or one whose owner label is another
// owner's.
func checkAttachOwner(in *dockerInspect, owner string) error {
	name := strings.TrimPrefix(in.Name, "/")
	have, ok := in.Config.Labels[OwnerLabel]
	switch {
	case !ok:
		return fmt.Errorf("container: %q is a container this package did not make; not attached", name)
	case have != owner:
		return fmt.Errorf("container: %q is a container of another owner; not attached", name)
	}
	return nil
}

// attachedConfig is the configuration of the container in, named name, as far
// as docker inspect says it. It is read back: the image, user, work directory,
// runtime (its name, and the family it belongs to), labels other than the
// owner label, network (none, or allow), bind and volume mounts, and the
// memory, PID and CPU limits. The CPU limit is read back from NanoCpus alone,
// so a container limited by quota instead reports none. Not read back: the
// environment (docker keeps the image's variables with the container's, and they
// cannot be told apart); SecretEnv is not read here but by Attach, from
// SecretEnvLabel, which this drops from the labels as it does OwnerLabel; the
// tmpfs mounts, the
// mounts' roles (each reads as the project role), the proxy of an allow
// network, its group and the hosts it may reach (they live in the proxy's rules and the
// configuration New was given).
// So an allow configuration from Attach is not one Validate accepts.
func attachedConfig(in *dockerInspect, name string) Config {
	c := Config{
		Name:    name,
		Image:   in.Config.Image,
		User:    in.Config.User,
		WorkDir: in.Config.WorkingDir,
	}
	rt := in.HostConfig.Runtime
	c.Runtime = RuntimeRunc
	if rt != "" {
		c.Runtime = runtimeFamily(rt)
	}
	if rt != "" && rt != string(c.Runtime) {
		c.RuntimeName = rt
	}
	switch mode := in.HostConfig.NetworkMode; {
	case mode == string(NetworkNone):
		c.Network.Mode = NetworkNone
	case mode != "" && mode == in.Config.Labels[groupLabel]:
		// A group's network is the first only of a container that has no other.
		c.Network.Mode = NetworkNone
	case mode == c.NetworkName():
		c.Network.Mode = NetworkAllow
	}
	if labels := maps.Clone(in.Config.Labels); labels != nil {
		delete(labels, OwnerLabel)
		delete(labels, SecretEnvLabel)
		if len(labels) > 0 {
			c.Labels = labels
		}
	}
	for _, m := range in.Mounts {
		switch m.Type {
		case "bind":
			c.Mounts = append(c.Mounts, Mount{Source: m.Source, Target: m.Destination, ReadOnly: !m.RW})
		case "volume":
			c.Mounts = append(c.Mounts, Mount{Source: m.Name, Target: m.Destination, ReadOnly: !m.RW, Volume: true})
		}
	}
	c.Limits.MemoryBytes = in.HostConfig.Memory
	if n := in.HostConfig.NanoCpus; n > 0 {
		c.Limits.CPUs = float64(n) / 1e9
	}
	if p := in.HostConfig.PidsLimit; p != nil {
		c.Limits.PIDs = *p
	}
	return c
}
