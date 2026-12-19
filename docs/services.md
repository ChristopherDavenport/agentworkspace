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
