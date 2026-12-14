// Package container is a container as a place over the docker CLI. It
// holds a container's configuration (Config, with its runtime, mounts,
// network, limits and labels), the docker command lines that make and run
// it (RunArgs, ExecArgv and OneShotArgs), and the made part of its place
// statement (Place). Its lifecycle makes one and holds it: New makes or
// reuses a container under the lock of its name, Container.Exec runs a
// command in it, Container.Close ends it, and Run runs a command once in a
// fresh one. List, Remove and Sweep find and clear the containers this
// package made. The package imports the standard library and this module's
// root package alone. It runs docker through the Docker seam, so its tests
// need no docker; the CLI is the default, and the docker build tag adds
// tests that run real containers. The lifecycle locks with flock, so it
// needs Unix. A container's network is none, which has no route out, or
// allow, which reaches the hosts its configuration names through an egress
// proxy sidecar. Allow's docker arguments exist (RunArgsVia, OneShotArgsVia,
// ProxyArgs, NetworkCreateArgs and EgressCreateArgs); the lifecycle does not
// start the sidecar yet, so New and Run refuse allow until it does.
package container
