//go:build docker

package checkout

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestDockerExecArgv makes a place with the Go cache mounted, then runs a command
// through the docker line ExecArgv gives, on real docker. The command prints the
// cache variable the place sets, its directory and its user: the cache variable is
// the place's, the directory is the place's workdir, and the user is this process's,
// which is not root. It runs with AGENTWORKSPACE_CHECKOUT_IMAGE, and the runtime
// AGENTWORKSPACE_CHECKOUT_RUNTIME (runsc when unset).
func TestDockerExecArgv(t *testing.T) {
	// The cache directories are not under /tmp: a cache mount there is refused, as
	// the other real-docker cache tests find (hostCacheDir).
	mod, build := hostCacheDir(t), hostCacheDir(t)
	p := goCachePlace(t, mod, build)
	p.make(agentworkspace.MakeRequest{Ecosystems: []string{"go"}})

	argv, err := p.m.ExecArgv(p.ctx, p.id, ExecRequest{
		Argv:        []string{"sh", "-c", `echo "$GOMODCACHE"; pwd; id -u`},
		Interactive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 2 || argv[0] != "docker" {
		t.Fatalf("ExecArgv = %q, want a docker command line", argv)
	}
	out, err := exec.CommandContext(p.ctx, argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("run %q: %v: %s", argv, err, out)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("output = %q, want the cache, the directory and the uid", out)
	}
	if lines[0] != mod {
		t.Errorf("GOMODCACHE in the place = %q, want %q", lines[0], mod)
	}
	if lines[1] != p.evalRepo {
		t.Errorf("the place's directory = %q, want its workdir %q", lines[1], p.evalRepo)
	}
	if want := strconv.Itoa(os.Getuid()); lines[2] != want || want == "0" {
		t.Errorf("the place's uid = %q, want this process's uid %s, which is not root", lines[2], want)
	}
}
