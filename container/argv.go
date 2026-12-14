package container

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// label is the label every container this package makes carries, so a
// listing can tell one from any other.
const label = "io.github.christopherdavenport.agentworkspace.container"

// configLabel carries the hash of the configuration a container was made
// from (Config.configHash), so New can tell a container it may reuse from
// one made from another configuration.
const configLabel = "io.github.christopherdavenport.agentworkspace.config"

// RunArgs are docker's arguments that make the container and keep it up:
// a detached run of the image with its process doing nothing but sleep,
// under the hardening, limits, network and mounts of the configuration.
// The tools run in the processes docker exec starts (ExecArgv).
func (c Config) RunArgs() []string {
	args := []string{"run", "-d", "--init", "--name", c.Name}
	args = append(args, c.sharedArgs()...)
	return append(args, c.Image, "sleep", "infinity")
}

// ExecArgv is the command line that runs argv in the container, as a process
// of its own: docker exec with stdin open, as the container's user, in dir
// (WorkDir when dir is empty), with env added to the container's
// environment. It starts with "docker", so a caller runs it as it is. env
// entries are NAME=value and go to docker as they are; Validate does not
// check them.
func (c Config) ExecArgv(argv []string, env []string, dir string) []string {
	if dir == "" {
		dir = c.WorkDir
	}
	args := []string{"docker", "exec", "-i", "--user", c.User, "-w", dir}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, c.Name)
	return append(args, argv...)
}

// OneShotArgs are docker's arguments that run argv once in a fresh
// container of the configuration and remove it when argv ends. The
// container takes Name as its name when Name is set, so a caller gives
// one-shot runs names of their own (Run gives each a random one): a name
// that is already in use, such as RunArgs' container's, makes docker refuse
// the run. Its hardening, limits, network, mounts and labels are the same
// as RunArgs'.
func (c Config) OneShotArgs(argv []string) []string {
	args := []string{"run", "--rm", "-i", "--init"}
	if c.Name != "" {
		args = append(args, "--name", c.Name)
	}
	args = append(args, c.sharedArgs()...)
	args = append(args, c.Image)
	return append(args, argv...)
}

// configHash is the hash of the configuration's docker arguments, the
// value of the config label. Name is not in it: a container is found by
// its name, and this says whether it was made from the same configuration.
// The arguments are joined with NUL, which no argument holds, so two
// different argument lists never join to the same text.
func (c Config) configHash() string {
	sum := sha256.Sum256([]byte(strings.Join(c.specArgs(), "\x00")))
	return hex.EncodeToString(sum[:])
}

// sharedArgs are the arguments RunArgs and OneShotArgs have in common: the
// configuration's own arguments (specArgs), then the config label, which
// is the hash of those arguments and so cannot be one of them.
func (c Config) sharedArgs() []string {
	return append(c.specArgs(), "--label", configLabel+"="+c.configHash())
}

// specArgs are the arguments RunArgs and OneShotArgs have in common: the
// labels, the runtime, the user, the hardening, the tmpfs and environment,
// the limits, the network, the mounts, the work directory and the process
// limit a sandbox needs.
func (c Config) specArgs() []string {
	args := []string{"--label", label + "=1"}
	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		args = append(args, "--label", k+"="+c.Labels[k])
	}
	args = append(args,
		"--runtime", c.runtimeName(),
		"--user", c.User,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
	)
	for _, t := range c.Tmpfs {
		args = append(args, "--tmpfs", t+":exec")
	}
	for _, e := range c.Env {
		args = append(args, "-e", e)
	}
	memory := strconv.FormatInt(c.Limits.MemoryBytes, 10)
	args = append(args,
		"--memory", memory, "--memory-swap", memory,
		"--cpus", strconv.FormatFloat(c.Limits.CPUs, 'f', -1, 64),
		"--pids-limit", strconv.FormatInt(c.Limits.PIDs, 10),
		"--network", string(c.Network),
	)
	for _, m := range c.Mounts {
		args = append(args, m.flags()...)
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
	return args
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

// flags are the docker arguments that mount m: a bind mount as -v, a
// volume as --mount, each read-only when it is.
func (m Mount) flags() []string {
	if m.Volume {
		spec := "type=volume,src=" + m.Source + ",dst=" + m.Target
		if m.ReadOnly {
			spec += ",readonly"
		}
		return []string{"--mount", spec}
	}
	spec := m.Source + ":" + m.Target
	if m.ReadOnly {
		spec += ":ro"
	}
	return []string{"-v", spec}
}
