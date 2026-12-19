# Services from a compose file

A maker runs services (a database, a queue, a fake) beside a place. The person
writes them as a docker compose file; the `compose` module reads it into plain
data, `agentworkspace.Service`, which the root checks (`ValidateServices`) and a
maker is given in `MakeRequest.Services`. `docker compose` never runs.

The rule is a **closed list**. A key the reader does not name is refused, not
passed through. Everything the file asks for is either carried exactly, replaced
by what the environment decides (with a note), or refused with a reason. The file
is read as YAML nodes, never decoded into a map or a struct, so there is no
unknown-key behaviour to rely on.

## The file as a whole

Refused, all reported together before any key is looked at: more than one
document; an alias, an anchor or a merge key (`<<`), with the line; a custom tag
(`!reset`); a mapping key that is not a string; a repeated key; nesting deeper
than 32; input over 1 MiB (`compose.MaxInputBytes`, checked before parsing); and
any `$` that is not the escape `$$`, which reads as `$`. There is no
interpolation: `${VAR}` and `$VAR` are refused.

| Top-level key | What happens |
| --- | --- |
| `services` | required, a mapping with at least one service |
| `volumes` | each entry must be null or empty: a volume is a name, and any option (`driver`, `driver_opts`, `external`, `name`, `labels`) is refused |
| `networks` | each entry must be null or empty, and is ignored with a note: the environment's network replaces it; any key is refused |
| `version`, `name` | ignored, with a note |
| `secrets`, `configs`, `include`, `x-*`, anything else | refused |

## Service keys honoured

| Key | Forms | Notes |
| --- | --- | --- |
| `image` | string | the maker never pulls: the image must be on the host, and the program's list of images must name it |
| `command`, `entrypoint` | list of strings, or a string | a string is split by shell-word rules (quotes and backslashes); an unquoted `\| & ; < > ( ) $ \` * ? [ ] { } ~ # !` is refused, use the list form; an empty list is refused |
| `environment` | mapping, or a list of `NAME=value` | a name with no value (null, or no `=`) is refused: it would pass the host's |
| `user`, `working_dir` | string | |
| `healthcheck` | `test` as `[CMD, ...]`, `[CMD-SHELL, s]` or a string (shell); `[NONE]` or `disable: true` is none; `interval`, `timeout`, `start_period` as `5s`, `1m30s`, `500ms`; `retries` | `test` is required: the image's own healthcheck is not read; `start_interval` is refused. The root bounds them: interval 1 to 300 s, timeout 1 to 120 s, start period 0 to 300 s, retries 1 to 20 (zero is the default) |
| `depends_on` | list of names, or a mapping to `condition: service_started \| service_healthy` | `restart`, `required` and `service_completed_successfully` are refused; `service_healthy` needs a healthcheck on the service depended on |
| `tmpfs` | path, or a list of paths | `path:options` is refused: a tmpfs has no options, its size is the maker's |
| `volumes` | `name:/target[:ro\|rw]`, or `{type: volume, source, target, read_only}` | the name must be declared under top-level `volumes`; a source starting with `/`, `.` or `~` (a host bind), `type: bind\|npipe\|cluster\|image`, an anonymous volume, a `volume:`, `bind:` or `tmpfs:` sub-option, any other mount option and any target at the docker socket are refused |
| `expose` | ports, as numbers or numeric strings | ranges and `/udp` are refused; nothing is published |
| `mem_limit` | bytes, or a number with `b`, `k`, `m`, `g`, `kb`, `mb`, `gb` | |
| `cpus`, `pids_limit` | number | |
| `deploy` | only `deploy.resources.limits.{cpus,memory,pids}` | any other `deploy` key is refused; a limit given in both forms is refused |

## Service keys overridden, with a note

The value is dropped, and the note says `<service>: <key> overridden: <why>`.

`networks`, `network_mode` (the environment's network replaces it); `restart`
(a service is not restarted behind the model's back); `container_name`,
`hostname`, `labels`, `runtime`, `stop_grace_period`, `stop_signal`, `init`,
`tty`, `stdin_open` (the environment decides); `mem_reservation`,
`mem_swappiness`, `memswap_limit`, `cpu_shares` (only the limit is read).

## Service keys refused, with a reason

| Keys | Why |
| --- | --- |
| `ports` | services are reached by name on the environment's network and nothing is published on the host; use `expose` |
| `build` | images are not built here: build it first and name the image |
| `env_file`, `secrets`, `configs`, `label_file` | reads a file or a secret from the host: put the values in `environment` |
| `privileged`, `cap_add`, `cap_drop`, `devices`, `pid`, `ipc`, `uts`, `userns_mode`, `security_opt`, `sysctls`, `cgroup`, `cgroup_parent`, `device_cgroup_rules`, `isolation`, `gpus`, `group_add`, `oom_kill_disable`, `oom_score_adj`, `credential_spec`, `storage_opt`, `blkio_config`, `use_api_socket` | changes what a service may do on the host, which the environment decides |
| `extra_hosts`, `dns`, `dns_search`, `dns_opt`, `links`, `external_links`, `mac_address`, `domainname` | a network setting, which the environment decides: services reach each other by name |
| `volumes_from` | shares another container's mounts: name the volume under `volumes` |
| `logging`, `attach`, `annotations` | the environment decides logging and attaching |
| `platform`, `pull_policy` | the maker never pulls: the image must be on the host already |
| `profiles`, `scale`, `extends`, `develop`, `provider`, `models`, `post_start`, `pre_stop` | a compose feature that needs docker compose, which never runs here |
| `shm_size`, `ulimits`, `cpu_count`, `cpu_percent`, `cpu_period`, `cpu_quota`, `cpu_rt_period`, `cpu_rt_runtime`, `cpuset` | only the environment's limits apply |
| `read_only` | the environment decides whether a service's root file system is writable |
| `x-*` | extension keys are not read |
| any other key | `not a key this reader knows` |

## What the root checks

`ValidateServices(services, caps)` checks the shape the reader produced and a
maker's bounds: names (`[a-z][a-z0-9-]{0,62}`, unique, not `place`, `box`, `proxy`
or `localhost`), images (no whitespace, no leading `-`, and in the program's list:
exactly, or `repo:*` for any tag of a repository, a digest listed exactly; an empty
list allows no image), environment names and sizes, users, absolute clean
directories that are not `/`, `/proc`, `/sys`, `/dev` or a docker socket, targets
used once, dependencies that exist without a cycle, healthchecks, ports, and limits
against a ceiling for each service and for the sum of all of them (a zero limit
counts as the maker's default). The reader checks the shape only (`AnyImage`, no
bounds); the maker applies its own. `ServiceOrder` gives the start order as levels.

## What a maker does with them

`checkout.DockerMaker` runs a request's `Services` (clone and rw mode) and serves them as an
`agentworkspace.ServiceRunner` (`Services`, `ServiceLogs`, `RestartService`, keyed by place id). The
reader above never runs docker; the maker never runs `docker compose` either. It starts each service itself, with
`container.StartServices`.

**Before anything is made.** `DockerOptions.Services` (`ServiceOptions`) holds what a request may name:

- `Caps` (`ServiceCaps`): counts and limits; zero numeric parts take `DefaultServiceCaps()`. `Caps.Images` lists the images
  that may be used, as `ValidateServices` reads it, and with no list (and no `AnyImage`) no service is allowed.
- A maker never pulls. Each image must be on the host already; a missing one fails the request with its name and the
  advice to pull it. Each image is read by its content id (`sha256:...`) and the services run by that id, so a tag that moves
  on afterwards changes nothing. The ids and each image's declared volumes are recorded in the place's manifest, with the
  services as given and the count of starts, so a restart, from this maker or a new one over the same state
  directory, uses what was made.
- `MaxHeld` (16): the most services one maker holds across its places. `ReadyWithin` (120 s, at most `container.MaxServiceReadyWithin`, 5 minutes, which is an error in `NewDocker` and
  `container.StartServices`, so a make is always well under `ServiceOrphanAge`) bounds the wait for every
  service to be ready. `VolumeBytes` (256 MiB) is the size of a named volume and of a declared directory.
- A `Persistent` place with services is refused for now.
- A request that is refused leaves nothing behind. A service that does not become ready, or any later step of the make that
  fails, ends everything made: the services' containers, the network and the volumes.

**Two networks.** The services and the place are on `<place>-svc`, an internal network (`--internal`, an isolated
gateway, no IPv6) with no route out. With network none, that network is the place's network. With network allow, the
place keeps its own network, where its egress proxy is, and is also connected to `<place>-svc`; the proxy's sidecar is
never on it, and the place's `NO_PROXY` gains the service names, so a service is reached by name and not through the
proxy. A service has no route to the proxy, to the network's gateway, to this machine's addresses or to the internet.

**A service container** is made `--pull never` from the image's content id, under the place's runtime, with `--init`, a
read-only root, `--cap-drop ALL` and only CHOWN, FOWNER, SETGID and SETUID back, `no-new-privileges`, no restart, memory
(swap included), CPU and process limits, a bounded json-file log, and `--network-alias <service name>`. Its environment
values are passed in docker's own environment, never in a command line. A service with no healthcheck of its own gets
`--no-healthcheck`, so ready means running; one with a healthcheck is ready when it passes. Writes are bounded: a
memory-backed directory (`VolumeBytes`) at each volume the image declares and at each `tmpfs` the file names, 64 MiB at
`/run` and `/tmp`, and each named volume is a size-capped memory-backed docker volume.

**Teardown.** `Return`, `Abandon`, a sweep of a gone place, and a failed make end the services, their network and their
volumes, each by exact name and label. `Sweep` also removes the services of a place that has no lock file when they are
older than `container.ServiceOrphanAge` (15 minutes), the leftovers of a make that crashed before its container was made.

**The place statement.** `Place.Services` lists each service (name, exposed ports, state at make). A place with network
none and services reports its network as mode `internal`, since it has an internal network with no route out, and a note
says so; a place with network allow keeps `allow` and gains a note. `NetworkInternal` is a new value of
`agentworkspace.NetworkMode`: **a consumer that validates the mode must accept it** (`Place.Validate` does). A place with
no services has the statement it had before, byte for byte.

**A restart starts the service empty.** Every directory a service writes is in memory, and docker unmounts a memory-backed
volume when its last container stops, so a restart in the same container would lose the data anyway. `RestartService`
therefore removes the service's container, removes and makes again the named volumes only that service mounts (a volume
another service mounts too is left as it is, and is no reason to refuse), makes the container again from the recorded image
id, waits for ready and counts the start. Dependents are not restarted. A volume is removed only when its owner and place
labels are this environment's, and a container found by name is read or removed only when it carries the environment's
service and place labels. A place name holding `-svc-` or `-vol-`, or ending in `-svc`, is refused, and so is a found
`-svc` network that is not internal with IPv6 off. A service whose container has vanished reads as failed, with the health
note `container is gone`; its output has control and bidirectional-control characters replaced.

**Failures a caller can tell apart.** The failures of a request for services are `*agentworkspace.ServiceError`, found
with `errors.As`, or all of them in a joined or wrapped error with `agentworkspace.ServiceErrors`. `Kind` is one of
`ServiceImageNotListed` (`ValidateServices` joins one for each image, with `Service` and `Image`), `ServiceImageMissing`
(not on the host), `ServiceNotReady` (`Service`, the `State` reached and the service's last `Output`, cleaned and clipped to
2 KiB; also a service that could not be started), `ServiceTooMany` (a count over a cap, or the maker's `MaxHeld`, in `Make`,
`Derive`, `Reopen` and a run) and `ServiceUnknown` (a `Plan.Services` name the place does not have; for a place with
none, the first name). The text of the error is what it always was, and no field holds an environment value, a host path or
a place id. Every other problem with a request is a plain error.

**Derived places.** A place made by `Derive` from a place with services gets its own, by default: fresh instances of the
same services (the same data, the same recorded image content ids and declared volumes, never the tag again), made
under the derived place's name on a network of its own, started before its container and recorded in its manifest. A
shared database would be a channel between two places that may not read each other, so nothing is shared. They are served
by `ServiceRunner` under the derived place's id and count against `MaxHeld`; a derive past it is refused with the reason
and leaves nothing. `DeriveRequest.WithoutServices` gives a place with none. Its statement lists them as a made place's
does. The services end with the place: `Drop`, the parent's end, a return and a sweep remove them. When the place
**rests** (`PeerPlaces.Rest`) its services' containers and volumes are removed, so **a resting place's service data does
not survive**, and what they held of `MaxHeld` is given back; the network stays, which the stopped container still points
at. `Reopen` starts fresh instances on that network before the container starts (refused, and the place still resting, if
the cap leaves no room), and the count of starts continues. While it rests the place has no services to read.

**Plan runs.** `Plan.Services` names services of the place the run is made from (each must be one, and a place with none
refuses a list); what they depend on is started too, in order. After the build step, which has no services and no
network, and before the run commands, the maker starts fresh instances (recorded ids) under a name of the run's own
(`<place container name of the run>-r`) on a network of the run's own; every run step container joins that network
and no other. They count against `MaxHeld`, and a run past it is refused before anything starts. `RunResult.Services`
is each one's state when the run steps ended, read before they were removed, so one that ended or was killed shows it.
They are removed when the run ends, by any path (success, failure, timeout, a cancelled context). They are not visible
through `ServiceRunner`, and the place's own services are never used by a run. A run that crashed leaves them under the run's
name, which the sweep of orphaned services finds by its rule (no lock file, older than `container.ServiceOrphanAge`), and
the run's cleanup by its label removes the containers and volumes.

The services are fresh for each run and shared by the commands of that run: one command can leave state in a service
(a row in a database) that a later command of the same run sees; the next run starts again from empty. `MaxHeld` counts
within one maker process: another process with its own maker over the same docker has its own count. While a run is
under way it holds the lock `container.LockServices` takes at the lock path of its services' name, from before they
start until after they are removed, and removes the lock file then. A sweep skips a name whose lock is held, so a run
longer than `ServiceOrphanAge` keeps its services; only a run that died (its lock released with its process) leaves
services the sweep removes once they are old.

**Not built yet:** pulling an image, services for a persistent place, and a health or log event (the tools read state).

