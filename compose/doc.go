// Package compose reads a docker compose file into the plain data a Maker is given
// to run services beside a place (agentworkspace.Service), and refuses what it cannot
// carry exactly.
//
// The rule is a closed list. Every key the reader accepts is named below; every other
// key is refused, with a reason where people will meet it, and "not a key this reader
// knows" otherwise. A key is never passed through because it is not on a deny list.
// docker compose never runs: the file is parsed as data, walked node by node, and
// turned into agentworkspace.Service values, whose shape agentworkspace.ValidateServices
// then checks. Nothing in the file reaches the host: no host path, no published port,
// no host environment, no file read, no variable interpolation.
//
// The file is refused as a whole, with every refusal in one error, if it holds more
// than one document, an alias, an anchor, a merge key (<<), a custom tag, a key that is
// not a string, a repeated key, nesting deeper than 32, input over MaxInputBytes, or a
// "$" that is not the escape "$$" (which reads as "$"). These are reported before the
// keys are looked at.
//
// Top level. Honoured: services (required), volumes (each entry null or empty: a
// volume is named and nothing else), networks (each entry null or empty; ignored, with
// a note). Ignored with a note: version, name. Every other key is refused, extension
// keys (x-...) and secrets, configs and include among them.
//
// Service keys honoured: image, command, entrypoint, environment, user, working_dir,
// healthcheck, depends_on, tmpfs, volumes, expose, mem_limit, cpus, pids_limit and
// deploy.resources.limits (cpus, memory, pids). Service keys overridden, with a note,
// because the environment decides them: networks, network_mode, restart,
// container_name, labels, runtime, hostname, stop_grace_period, stop_signal, init, tty,
// stdin_open, mem_reservation, mem_swappiness, memswap_limit, cpu_shares. Every other
// service key is refused; docs/services.md has the reason for each.
package compose
