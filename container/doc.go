// Package container is a container as a place over the docker CLI. It
// holds a container's configuration (Config, with its runtime, mounts,
// network, limits and labels), the docker command lines that make and run
// it (RunArgs, ExecArgv and OneShotArgs), and the made part of its place
// statement (Place). The package imports the standard library and this
// module's root package alone, and it runs docker through the Docker seam,
// so its tests need no docker. This release has the configuration and the
// command lines; the container's lifecycle follows. Only network none
// exists yet: a container has no route out of its own network.
package container
