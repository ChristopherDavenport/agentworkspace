package container

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

// label is the label every container this package makes carries, so a
// listing can tell one from any other.
const label = "io.github.christopherdavenport.agentworkspace.container"

// RunArgs are docker's arguments that make the container and keep it up: a
// detached run of the image whose process is sleep, under the hardening,
// limits, network and mounts of the configuration. The tools run in the
// processes docker exec starts (ExecArgv). It refuses a configuration that
// Validate refuses, one whose bind mounts cannot be resolved, and a network
// allow, which needs the sidecar's address: RunArgsVia gives those. It also
// refuses a Config.Env entry whose name Config.SecretEnv lists, which
// arguments alone cannot carry: New does.
func (c Config) RunArgs() ([]string, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Network.Mode == NetworkAllow {
		return nil, errors.New("container: a network allow needs the proxy's address: call RunArgsVia")
	}
	args, env, err := c.runArgs(netip.AddrPort{})
	return argsOnly("RunArgs", args, env, err)
}

// RunArgsVia is RunArgs for a network allow: the same command line, with the
// proxy variables set to proxyAddr, the address the sidecar listens on, which
// is known only once the sidecar runs. It refuses a network other than allow,
// an address that is not valid, and the configurations RunArgs refuses.
func (c Config) RunArgsVia(proxyAddr netip.AddrPort) ([]string, error) {
	if err := c.checkVia(proxyAddr); err != nil {
		return nil, err
	}
	args, env, err := c.runArgs(proxyAddr)
	return argsOnly("RunArgsVia", args, env, err)
}

// runArgs is RunArgs' command line, with via as the proxy's address for an
// allow network (zero for none), and the environment of the docker process
// that takes it: the NAME=value entries of the secret variables.
func (c Config) runArgs(via netip.AddrPort) (args, env []string, err error) {
	shared, env, err := c.specArgs(via)
	if err != nil {
		return nil, nil, err
	}
	args = []string{"run", "-d", "--init", "--name", c.Name}
	args = append(args, shared...)
	return append(args, "--entrypoint", "sleep", c.Image, "infinity"), env, nil
}

// checkedRunArgs is RunArgs, or RunArgsVia for a network allow at via, with
// the docker environment its command needs besides: the checks of the
// exported builder, none of its refusal of a secret. New uses it.
func (c Config) checkedRunArgs(via netip.AddrPort) (args, env []string, err error) {
	if err := c.checkFor(via); err != nil {
		return nil, nil, err
	}
	return c.runArgs(via)
}

// checkedOneShotArgs is OneShotArgs, or OneShotArgsVia for a network allow at
// via, with the docker environment its command needs besides, as
// checkedRunArgs is RunArgs'. Run uses it.
func (c Config) checkedOneShotArgs(via netip.AddrPort, argv []string) (args, env []string, err error) {
	if err := c.checkFor(via); err != nil {
		return nil, nil, err
	}
	return c.oneShotArgs(via, argv)
}

// checkFor is the check the exported builders make before their command line:
// Validate, and for a network allow the address of the proxy (checkVia). For
// any other network, via is not used.
func (c Config) checkFor(via netip.AddrPort) error {
	if c.Network.Mode == NetworkAllow {
		return c.checkVia(via)
	}
	return c.Validate()
}

// argsOnly is the result of an exported builder, whose caller gets arguments
// and no docker environment: args when the builder's command line needs none,
// and an error naming the secret variables when it does, since a command line
// without their values would have docker copy the host's variable of that
// name, or none. fn is the builder's name. A builder's own error comes first.
func argsOnly(fn string, args, env []string, err error) ([]string, error) {
	switch {
	case err != nil:
		return nil, err
	case len(env) > 0:
		return nil, fmt.Errorf("container: %s cannot carry the secret variable(s) %s: a command line holds no value, and the lifecycle (New, Run, RunStream, Exec and ExecStream) passes it in docker's environment", fn, strings.Join(envNames(env), ", "))
	}
	return args, nil
}

// envNames are the names of the NAME=value entries, in order.
func envNames(entries []string) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i], _, _ = strings.Cut(e, "=")
	}
	return names
}

// secretNames is the set of c.SecretEnv.
func (c Config) secretNames() map[string]bool {
	set := make(map[string]bool, len(c.SecretEnv))
	for _, n := range c.SecretEnv {
		set[n] = true
	}
	return set
}

// envFlags are the -e flags that give docker the NAME=value entries, and the
// environment of the docker process that takes them. An entry whose name is
// secret is passed as -e NAME, once however often it is given, and its entry
// goes to env, the last value given a name winning; every other entry is
// passed whole, in place. env is nil when no entry is secret.
func (c Config) envFlags(entries []string) (flags, env []string) {
	secret := c.secretNames()
	at := make(map[string]int)
	for _, e := range entries {
		name, _, _ := strings.Cut(e, "=")
		if !secret[name] {
			flags = append(flags, "-e", e)
			continue
		}
		if i, ok := at[name]; ok {
			env[i] = e
			continue
		}
		at[name] = len(env)
		env = append(env, e)
		flags = append(flags, "-e", name)
	}
	return flags, env
}

// hasSecret reports whether one of the NAME=value entries has a secret's name.
func (c Config) hasSecret(entries []string) bool {
	secret := c.secretNames()
	for _, name := range envNames(entries) {
		if secret[name] {
			return true
		}
	}
	return false
}

// ExecArgv is the command line that runs argv in the container, as a process
// of its own: docker exec with stdin open, as the container's user, in dir
// (WorkDir when dir is empty), with env added to the container's environment.
// It starts with "docker", so a caller runs it as it is. argv is not empty.
// Each env entry must be NAME=value with a valid name: an entry with no '='
// would make docker copy the host's variable of that name into the command,
// so it is refused. The container's name and user are checked by the rules
// Validate applies to them, so a command never names a container or a user
// the configuration could not have made; the rest of the configuration is not
// checked here (it needs no host paths), so a caller that wants all of it
// checked calls Validate first. An env entry whose name Config.SecretEnv lists
// is refused, as arguments alone cannot carry its value: Container.Exec does.
func (c Config) ExecArgv(argv []string, env []string, dir string) ([]string, error) {
	args, denv, err := c.execArgv(argv, env, dir, true)
	return argsOnly("ExecArgv", args, denv, err)
}

// ExecArgvStdin is ExecArgv with the command's standard input open only when
// stdin is set: docker exec -i when it is, and no -i when it is not, so the
// command reads nothing from its caller. Its checks are ExecArgv's.
func (c Config) ExecArgvStdin(argv []string, env []string, dir string, stdin bool) ([]string, error) {
	args, denv, err := c.execArgv(argv, env, dir, stdin)
	return argsOnly("ExecArgvStdin", args, denv, err)
}

// execArgv is ExecArgvStdin's command line, and the environment of the docker
// process that takes it: the NAME=value entries of env whose names are secret,
// which the command line names as -e NAME alone.
func (c Config) execArgv(argv []string, env []string, dir string, stdin bool) (args, denv []string, err error) {
	if len(argv) == 0 {
		return nil, nil, errors.New("container: a command needs an argv, and this one is empty")
	}
	for i, e := range env {
		if !envEntryValid(e) {
			return nil, nil, errors.New("container: " + envEntryError(i, e))
		}
	}
	if err := nameError(c.Name); err != nil {
		return nil, nil, err
	}
	if err := userError(c.User); err != nil {
		return nil, nil, err
	}
	if dir == "" {
		dir = c.WorkDir
	}
	args = []string{"docker", "exec"}
	if stdin {
		args = append(args, "-i")
	}
	args = append(args, "--user", c.User, "-w", dir)
	var flags []string
	flags, denv = c.envFlags(env)
	args = append(args, flags...)
	args = append(args, c.Name)
	return append(args, argv...), denv, nil
}

// OneShotArgs are docker's arguments that run argv once in a fresh container
// of the configuration and remove it when argv ends. argv[0] is the command
// and the image's entrypoint is replaced by it; argv[1:] are its arguments.
// The container is named Name, so a caller gives one-shot runs names of
// their own (Run gives each a random one): a name that is already in use,
// such as RunArgs' container's, makes docker refuse the run. Its hardening,
// limits, network, mounts and labels are the same as RunArgs'. It refuses an
// empty argv, an empty argv[0], a configuration that Validate refuses, one
// whose bind mounts cannot be resolved, and a network allow, which needs the
// sidecar's address: OneShotArgsVia gives those. It also refuses a Config.Env
// entry whose name Config.SecretEnv lists, which arguments alone cannot carry:
// Run does.
func (c Config) OneShotArgs(argv []string) ([]string, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Network.Mode == NetworkAllow {
		return nil, errors.New("container: a network allow needs the proxy's address: call OneShotArgsVia")
	}
	args, env, err := c.oneShotArgs(netip.AddrPort{}, argv)
	return argsOnly("OneShotArgs", args, env, err)
}

// OneShotArgsVia is OneShotArgs for a network allow: the same command line,
// with the proxy variables set to proxyAddr, as RunArgsVia's are. It refuses
// what RunArgsVia refuses, and an empty argv as OneShotArgs does.
func (c Config) OneShotArgsVia(proxyAddr netip.AddrPort, argv []string) ([]string, error) {
	if err := c.checkVia(proxyAddr); err != nil {
		return nil, err
	}
	args, env, err := c.oneShotArgs(proxyAddr, argv)
	return argsOnly("OneShotArgsVia", args, env, err)
}

// oneShotArgs is OneShotArgs' command line, with via as the proxy's address
// for an allow network (zero for none), and the environment of the docker
// process that takes it. argv is checked here.
func (c Config) oneShotArgs(via netip.AddrPort, argv []string) (args, env []string, err error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, errors.New("container: a command needs an argv, and its first word is empty or missing")
	}
	shared, env, err := c.specArgs(via)
	if err != nil {
		return nil, nil, err
	}
	args = []string{"run", "--rm", "-i", "--init", "--name", c.Name}
	args = append(args, shared...)
	args = append(args, "--entrypoint", argv[0], c.Image)
	return append(args, argv[1:]...), env, nil
}

// specArgs are the arguments RunArgs and OneShotArgs have in common: the
// labels, the runtime, the user, the hardening, the tmpfs and environment,
// the limits, the network, the mounts, the work directory and the process
// limit a sandbox needs. A network allow adds the proxy variables after the
// configuration's own environment, set to via, and joins the container to its
// own internal network (NetworkName). A bind mount's source is the resolved
// path its check (Mount.source) gives, so a mount that check refuses has no
// arguments. An environment entry whose name is secret is passed as -e NAME,
// and env is the environment the docker process that takes the arguments
// needs, holding those entries' NAME=value (see envFlags). A caller that makes
// a container with these arguments, such as docker create, passes env to a
// Docker that is an EnvDocker (dockerOutputEnv does).
func (c Config) specArgs(via netip.AddrPort) (args, env []string, err error) {
	if c.Network.Mode == NetworkAllow && !via.IsValid() {
		return nil, nil, errors.New("container: a network allow needs the proxy's address")
	}
	args = []string{"--label", label + "=1"}
	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		args = append(args, "--label", k+"="+c.Labels[k])
	}
	args = append(args,
		"--runtime", c.runtimeName(),
		"--user", c.User,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		// A container's output is read through docker exec and run, not
		// its log, which the daemon would keep.
		"--log-driver", "none",
	)
	for _, t := range c.Tmpfs {
		args = append(args, "--tmpfs", t.flag())
	}
	var flags []string
	flags, env = c.envFlags(c.Env)
	args = append(args, flags...)
	if c.Network.Mode == NetworkAllow {
		for _, e := range proxyEnv(via, c.directNames()...) {
			args = append(args, "-e", e)
		}
	}
	// Kata sizes the virtual machine by annotations it reads when the machine
	// starts, the vCPUs the limit's CPUs rounded up and the memory the limit in
	// MiB; with --cpus and --memory it resizes by hotplug, which fails under
	// nested virtualization such as WSL2 (limitArgs).
	args = append(args, limitArgs(c.Runtime, c.Limits)...)
	args = append(args,
		"--pids-limit", strconv.FormatInt(c.Limits.PIDs, 10),
	)
	if n := c.networkArg(); c.Group == nil || n != string(NetworkNone) {
		args = append(args, "--network", n)
	}
	if c.Group != nil {
		args = append(args, c.Group.args()...)
	}
	for _, m := range c.Mounts {
		mflags, err := m.flags()
		if err != nil {
			return nil, nil, fmt.Errorf("container: mount %q: %w", m.Target, err)
		}
		args = append(args, mflags...)
	}
	args = append(args, "-w", c.WorkDir)
	if !c.Runtime.hostKernel() {
		// A sandbox's processes are not this machine's: gVisor's and
		// Kata's are counted by their own kernel, so --pids-limit, a
		// cgroup on this machine, does not reach them. A process limit
		// for the container's user does, enforced by that kernel.
		pids := strconv.FormatInt(c.Limits.PIDs, 10)
		args = append(args, "--ulimit", "nproc="+pids+":"+pids)
	}
	return args, env, nil
}

// directNames are what an allow container reaches past its proxy: its services' names, and
// the domain of its group's members, whose names are not all known when it starts.
func (c Config) directNames() []string {
	if c.Group == nil {
		return c.ServiceNames
	}
	return append(slices.Clone(c.ServiceNames), "."+GroupDomain)
}

// networkArg is the value of docker's --network: none, or for an allow
// network the container's own internal network (NetworkName).
func (c Config) networkArg() string {
	if c.Network.Mode == NetworkNone && c.ServicesOf != "" {
		return ServiceNetworkName(c.ServicesOf)
	}
	if c.Network.Mode == NetworkNone && c.ServiceNetwork {
		return ServiceNetworkName(c.Name)
	}
	if c.Network.Mode == NetworkAllow {
		return c.NetworkName()
	}
	return string(c.Network.Mode)
}

// runtimeName is the runtime docker is told: RuntimeName when it is set,
// Runtime otherwise.
func (c Config) runtimeName() string {
	if c.RuntimeName != "" {
		return c.RuntimeName
	}
	return string(c.Runtime)
}

// hostKernel reports whether the runtime runs a container's processes on
// this machine's kernel, as runc does, where --pids-limit holds and a
// user's process limit would count the user's every process here.
func (r Runtime) hostKernel() bool {
	return r == RuntimeRunc
}

// flags are the docker arguments that mount m, as --mount: a bind mount
// with type=bind, which docker refuses when its source is missing, rather
// than creating it as root, and whose source is the resolved path Mount.source
// gives; a volume with volume-nocopy, so docker does not copy the image's
// files into it. Each is read-only when it is. A bind whose source is refused
// has no flags.
func (m Mount) flags() ([]string, error) {
	var spec string
	if m.Volume {
		spec = "type=volume,src=" + m.Source + ",dst=" + m.Target + ",volume-nocopy"
	} else {
		src, err := m.source()
		if err != nil {
			return nil, err
		}
		spec = "type=bind,src=" + src + ",dst=" + m.Target
	}
	if m.ReadOnly {
		spec += ",readonly"
	}
	return []string{"--mount", spec}, nil
}

// flag is the value of docker's --tmpfs for t: the path with exec allowed,
// the mode (01777 when Mode is zero) and the size when one is set.
func (t Tmpfs) flag() string {
	perm := uint64(0o1777)
	if t.Mode != 0 {
		perm = uint64(t.Mode.Perm())
		if t.Mode&os.ModeSticky != 0 {
			perm |= 0o1000
		}
	}
	spec := t.Path + ":exec,mode=" + strconv.FormatUint(perm, 8)
	if t.SizeBytes > 0 {
		spec += ",size=" + strconv.FormatInt(t.SizeBytes, 10)
	}
	return spec
}
