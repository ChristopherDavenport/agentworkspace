// Command proxy is the egress proxy a network allow sidecar runs in the docker
// tests: container.ProxyMain with the arguments the sidecar gives, which are
// the proxy's own flags. The docker tests build it; it is not a program of the
// package, and the package's own tests never build it.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

func main() {
	os.Exit(run())
}

// run serves the proxy until a signal ends it, and returns the exit code.
func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := container.ProxyMain(ctx, os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
