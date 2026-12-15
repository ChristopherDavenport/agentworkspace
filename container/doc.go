// Package container is a container as a place over the docker CLI. It
// holds a container's configuration (Config, with its runtime, mounts,
// network, limits and labels), the docker command lines that make and run
// it (RunArgs, ExecArgv and OneShotArgs), and the made part of its place
// statement (Place). Its lifecycle makes one and holds it: New makes or
// reuses a container under the lock of its name, Container.Exec runs a
// command in it, Container.Close ends it, Attach takes back a running one by
// its id under its lock, for a recovery, and Run runs a command once in a
// fresh one. List, Remove and Sweep find and clear the containers this
// package made. The package imports the standard library and this module's
// root package alone. It runs docker through the Docker seam, so its tests
// need no docker; the CLI is the default, and the docker build tag adds
// tests that run real containers. The lifecycle locks with flock, so it
// needs Unix. A container's network is none, which has no route out, or
// allow, which reaches the hosts its configuration names through an egress
// proxy sidecar. New and Run start an allow container's sidecar and its
// network before the container, and end them with it. Remove and Sweep clear
// what a box left (its sidecar, its network and its rules), and Sweep also
// clears the egress of a box with no container left.
package container
