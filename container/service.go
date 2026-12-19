package container

// A service is a container that runs beside a place for as long as it does: a
// database, a queue, a fake. This file is its docker command lines, as RunArgs is the
// place's: the environment's network, a named volume, and the service's own container,
// all built from plain data and tested without docker. service_env.go starts, reads and
// ends them.
//
// A service differs from a place in what it is allowed: it runs as the image says (a
// stock database image starts as root), with four capabilities to chown what it owns and
// drop to its own user, no way to get more, a read-only root file system, and memory-backed
// directories of a fixed size wherever it must write. It joins the environment's internal
// network (ServiceNetworkName) by its name and nothing else: no published port, no host
// path, no host environment.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// serviceLabel is the label a service's container, and its volumes, carry, with the
// service's name as its value.
const serviceLabel = label + ".service"

// Sizes of a service's memory-backed directories, when a spec names none.
const (
	// DefaultServiceVolumeBytes is the size of a named volume, and of a tmpfs the service or
	// its image declares.
	DefaultServiceVolumeBytes int64 = 256 << 20
	// serviceTmpBytes is the size of /run and /tmp.
	serviceTmpBytes int64 = 64 << 20
)

// ServiceNetworkName is the name of the environment's network for the place named place:
// the services and the place are on it, and it has no route out.
func ServiceNetworkName(place string) string { return place + "-svc" }

// ServiceContainerName is the name of the container of the service named service in the
// environment of the place named place.
func ServiceContainerName(place, service string) string { return place + "-svc-" + service }

// ServiceVolumeName is the name of the docker volume for the volume named volume in the
// environment of the place named place.
func ServiceVolumeName(place, volume string) string { return place + "-vol-" + volume }

// ServiceSpec is what the container of one service is made from.
type ServiceSpec struct {
	// Place is the name of the place's container, which names everything of the environment.
	Place string
	// Service is the service as the file gave it.
	Service workspace.Service
	// ImageID is the image's content id (sha256:...), which the container is made from, so a
	// tag that moved on is not run.
	ImageID string
	// Runtime and RuntimeName are the place's.
	Runtime     Runtime
	RuntimeName string
	// Limits are the service's limits with the maker's defaults applied: every field is
	// positive.
	Limits Limits
	// ImageVolumes are the paths the image declares as volumes (ImageVolumes reads them).
	// Each is a memory-backed directory unless a named volume is mounted there.
	ImageVolumes []string
	// VolumeBytes is the size of each named volume and of each tmpfs the service or its
	// image declares. Zero is DefaultServiceVolumeBytes.
	VolumeBytes int64
	// Labels are labels the container, and the volumes it mounts, carry beside this
	// package's, such as the checkout's place id.
	Labels map[string]string
}

// Name is the service's container name.
func (s ServiceSpec) Name() string { return ServiceContainerName(s.Place, s.Service.Name) }

func (s ServiceSpec) volumeBytes() int64 {
	if s.VolumeBytes > 0 {
		return s.VolumeBytes
	}
	return DefaultServiceVolumeBytes
}

// check refuses a spec the builders cannot make a safe command line of.
func (s ServiceSpec) check() error {
	if err := nameError(s.Place); err != nil {
		return err
	}
	if err := nameError(s.Name()); err != nil {
		return err
	}
	switch {
	case !imageID.MatchString(s.ImageID):
		return fmt.Errorf("container: service %s: the image id %q is not sha256: and 64 lowercase hex digits", s.Service.Name, s.ImageID)
	case s.Runtime != RuntimeRunc && s.Runtime != RuntimeRunsc && s.Runtime != RuntimeKata:
		return fmt.Errorf("container: service %s: runtime %q is not runsc, kata or runc", s.Service.Name, s.Runtime)
	case !(s.Limits.CPUs > 0) || math.IsInf(s.Limits.CPUs, 0) || s.Limits.MemoryBytes <= 0 || s.Limits.PIDs <= 0:
		return fmt.Errorf("container: service %s: limits %+v are not all positive", s.Service.Name, s.Limits)
	}
	if s.RuntimeName != "" && !token.MatchString(s.RuntimeName) {
		return fmt.Errorf("container: service %s: runtime name %q is not a docker runtime name", s.Service.Name, s.RuntimeName)
	}
	for k := range s.Service.Environment {
		if !envName.MatchString(k) {
			return fmt.Errorf("container: service %s: environment name %q is not an identifier", s.Service.Name, k)
		}
		// A value goes in the docker process's environment, so a name that changes how
		// docker runs is refused, as for a secret of a place.
		if reservedSecretName(k) {
			return fmt.Errorf("container: service %s: environment name %q is one the docker command reads; choose another", s.Service.Name, k)
		}
	}
	if u := s.Service.User; u != "" && (strings.HasPrefix(u, "-") || strings.ContainsAny(u, " \t\n")) {
		return fmt.Errorf("container: service %s: user %q is not a user", s.Service.Name, u)
	}
	for _, v := range s.Service.Volumes {
		if err := workspace.ServiceNameError(v.Name); err != nil {
			return fmt.Errorf("container: service %s: volume name: %w", s.Service.Name, err)
		}
		if err := workspace.ServicePathError(v.Target); err != nil {
			return fmt.Errorf("container: service %s: volume %s: %w", s.Service.Name, v.Name, err)
		}
	}
	for _, p := range slices.Concat(s.ImageVolumes, s.Service.Tmpfs, []string{s.Service.WorkingDir}) {
		if p == "" {
			continue
		}
		if err := workspace.ServicePathError(p); err != nil {
			return fmt.Errorf("container: service %s: %w", s.Service.Name, err)
		}
	}
	return nil
}

// limitArgs are the arguments that limit a container: Kata sizes its virtual machine by
// annotations, which it reads when the machine starts, and the other runtimes by
// --memory and --cpus. specArgs and ServiceRunArgs share them.
func limitArgs(r Runtime, l Limits) []string {
	if r == RuntimeKata {
		vcpus := max(1, int(math.Ceil(l.CPUs)))
		mib := max(1, l.MemoryBytes>>20)
		return []string{
			"--annotation", "io.katacontainers.config.hypervisor.default_vcpus=" + strconv.Itoa(vcpus),
			"--annotation", "io.katacontainers.config.hypervisor.default_memory=" + strconv.FormatInt(mib, 10),
		}
	}
	memory := strconv.FormatInt(l.MemoryBytes, 10)
	return []string{
		"--memory", memory, "--memory-swap", memory,
		"--cpus", strconv.FormatFloat(l.CPUs, 'f', -1, 64),
	}
}

// ServiceRunArgs are docker's arguments that make and start the service's container,
// owned by owner: detached, with an init process, never pulling, from the image's content
// id, read-only with memory-backed directories where it writes, four capabilities and no
// way to gain more, limited, on the environment's network under its name, and with the
// healthcheck the file gave it or none at all (the image's own is switched off, so
// "running" means ready when the file named none). The environment's values are in the
// arguments, so a caller never prints them.
func (s ServiceSpec) ServiceRunArgs(owner string) (args, env []string, err error) {
	if err := s.check(); err != nil {
		return nil, nil, err
	}
	sv := s.Service
	args = []string{"run", "-d", "--init", "--pull", "never", "--name", s.Name(),
		"--label", label + "=1", "--label", OwnerLabel + "=" + owner, "--label", serviceLabel + "=" + sv.Name}
	for _, k := range slices.Sorted(maps.Keys(s.Labels)) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	args = append(args, "--runtime", s.runtimeName(),
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "FOWNER", "--cap-add", "SETGID", "--cap-add", "SETUID",
		"--security-opt", "no-new-privileges",
		"--read-only", "--restart", "no",
	)
	args = append(args, limitArgs(s.Runtime, s.Limits)...)
	args = append(args, "--pids-limit", strconv.FormatInt(s.Limits.PIDs, 10))
	if !s.Runtime.hostKernel() {
		pids := strconv.FormatInt(s.Limits.PIDs, 10)
		args = append(args, "--ulimit", "nproc="+pids+":"+pids)
	}
	args = append(args,
		"--log-driver", "json-file", "--log-opt", "max-size=1m", "--log-opt", "max-file=2",
		"--network", ServiceNetworkName(s.Place), "--network-alias", sv.Name,
	)
	if sv.User != "" {
		args = append(args, "--user", sv.User)
	}
	if sv.WorkingDir != "" {
		args = append(args, "-w", sv.WorkingDir)
	}
	for _, k := range slices.Sorted(maps.Keys(sv.Environment)) {
		// Only the name is an argument; the value is in the docker process's own
		// environment (EnvDocker), so no error or log of ours holds it.
		args = append(args, "-e", k)
		env = append(env, k+"="+sv.Environment[k])
	}
	args = append(args, s.writeArgs()...)
	args = append(args, healthArgs(sv.Healthcheck)...)
	if len(sv.Entrypoint) > 0 {
		args = append(args, "--entrypoint", sv.Entrypoint[0])
	}
	args = append(args, s.ImageID)
	if len(sv.Entrypoint) > 1 {
		args = append(args, sv.Entrypoint[1:]...)
	}
	return append(args, sv.Command...), env, nil
}

func (s ServiceSpec) runtimeName() string {
	if s.RuntimeName != "" {
		return s.RuntimeName
	}
	return string(s.Runtime)
}

// writeArgs are the mounts: a named volume where the file put one, else a memory-backed
// directory of fixed size for each path the service or its image declares, and /run and
// /tmp. A target is mounted once; a volume wins over a tmpfs, a tmpfs the service named
// over one the image declared, and those over the defaults.
func (s ServiceSpec) writeArgs() []string {
	size := strconv.FormatInt(s.volumeBytes(), 10)
	var args []string
	taken := map[string]bool{}
	for _, v := range s.Service.Volumes {
		spec := "type=volume,src=" + ServiceVolumeName(s.Place, v.Name) + ",dst=" + v.Target + ",volume-nocopy"
		if v.ReadOnly {
			spec += ",readonly"
		}
		args = append(args, "--mount", spec)
		taken[v.Target] = true
	}
	add := func(p, opts string) {
		if !taken[p] {
			taken[p] = true
			args = append(args, "--tmpfs", p+":"+opts)
		}
	}
	for _, p := range s.Service.Tmpfs {
		add(p, "rw,nosuid,nodev,size="+size)
	}
	for _, p := range s.ImageVolumes {
		add(p, "rw,nosuid,nodev,size="+size)
	}
	tmp := strconv.FormatInt(serviceTmpBytes, 10)
	add("/run", "rw,nosuid,nodev,size="+tmp)
	add("/tmp", "rw,nosuid,nodev,mode=1777,size="+tmp)
	return args
}

// healthArgs are the healthcheck's flags, or --no-healthcheck. The docker CLI takes a
// check only as a string it runs with the container's shell, so the exec form is joined
// with each word single-quoted; the shape ["/bin/sh","-c",s] the reader makes of a shell
// check passes s as it is. An image with no /bin/sh cannot run a check.
func healthArgs(h *workspace.ServiceHealthcheck) []string {
	if h == nil {
		return []string{"--no-healthcheck"}
	}
	cmd := ""
	if len(h.Test) == 3 && h.Test[0] == "/bin/sh" && h.Test[1] == "-c" {
		cmd = h.Test[2]
	} else {
		words := make([]string, len(h.Test))
		for i, w := range h.Test {
			words[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		cmd = strings.Join(words, " ")
	}
	args := []string{"--health-cmd", cmd}
	secs := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "s" }
	if h.IntervalSeconds > 0 {
		args = append(args, "--health-interval", secs(h.IntervalSeconds))
	}
	if h.TimeoutSeconds > 0 {
		args = append(args, "--health-timeout", secs(h.TimeoutSeconds))
	}
	if h.StartPeriodSeconds > 0 {
		args = append(args, "--health-start-period", secs(h.StartPeriodSeconds))
	}
	if h.Retries > 0 {
		args = append(args, "--health-retries", strconv.Itoa(h.Retries))
	}
	return args
}

// ServiceNetworkCreateArgs are docker's arguments that make the environment's network of
// the place named place: made as the egress network's sibling NetworkCreateArgs makes an
// allow container's, internal with an isolated gateway and no IPv6, so it has no route out
// and does not reach this machine's services through its gateway. It carries the owner's
// label and labels.
func ServiceNetworkCreateArgs(place, owner string, labels map[string]string) []string {
	return networkCreateArgs(ServiceNetworkName(place), owner, labels)
}

// networkCreateArgs are the arguments of an internal network named name.
func networkCreateArgs(name, owner string, labels map[string]string) []string {
	args := []string{
		"network", "create", "--internal", "--ipv6=false",
		"-o", "com.docker.network.bridge.gateway_mode_ipv4=isolated",
		"--label", label + "=1",
		"--label", OwnerLabel + "=" + owner,
	}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return append(args, name)
}

// ServiceVolumeCreateArgs are docker's arguments that make the volume named volume of the
// place's environment: a memory-backed local volume of size bytes, so what a service
// writes there is capped and gone with the volume. It carries the owner's label, the
// service label naming every service that mounts it (a comma list, for a restart's
// refusal) and labels.
func ServiceVolumeCreateArgs(place, volume, owner string, bytes int64, mountedBy []string, labels map[string]string) []string {
	if bytes <= 0 {
		bytes = DefaultServiceVolumeBytes
	}
	args := []string{
		"volume", "create", "--driver", "local",
		"--opt", "type=tmpfs", "--opt", "device=tmpfs",
		"--opt", "o=size=" + strconv.FormatInt(bytes, 10) + ",nosuid,nodev",
		"--label", label + "=1", "--label", OwnerLabel + "=" + owner,
		"--label", serviceLabel + "=" + strings.Join(mountedBy, ","),
	}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return append(args, ServiceVolumeName(place, volume))
}

// ImageVolumes are the paths image declares as volumes (docker's VOLUME), read with
// docker image inspect, sorted. Each must pass workspace.ServicePathError, or the image is
// refused: a path the file never named is held to the rules of those it did. The image
// must already be on the host.
func ImageVolumes(ctx context.Context, d Docker, image string) ([]string, error) {
	if err := checkImage(image); err != nil {
		return nil, err
	}
	out, err := dockerOutput(ctx, orCLI(d), []string{"image", "inspect", "--format", "{{json .Config.Volumes}}", image}, nil)
	if err != nil {
		return nil, fmt.Errorf("container: image %q volumes: %w", image, err)
	}
	var vols map[string]struct{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &vols); err != nil {
		return nil, fmt.Errorf("container: image %q volumes are not a mapping: %w", image, err)
	}
	paths := slices.Sorted(maps.Keys(vols))
	for _, p := range paths {
		if err := workspace.ServicePathError(p); err != nil {
			return nil, fmt.Errorf("container: image %q declares a volume that a service may not have: %w", image, err)
		}
	}
	return paths, nil
}
