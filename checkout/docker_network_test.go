//go:build docker

package checkout

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// fetchURL is a shell command that asks for url from inside the place and exits 0
// when it is reached. It uses curl, which prints the HTTP status, or wget when the
// image has no curl. Both are bounded by a timeout, so an unreachable host fails
// rather than hangs.
func fetchURL(url string) string {
	return fmt.Sprintf(`if command -v curl >/dev/null 2>&1; then exec curl -sS -o /dev/null -m 30 -w '%%{http_code}' %[1]s; else exec wget -q -O /dev/null -T 30 %[1]s; fi`, url)
}

// reaches runs fetchURL(url) in the place's container and reports whether the
// host answered, with what the command printed for the failure message.
func (p *realPlace) reaches(url string) (bool, string) {
	p.t.Helper()
	o, e, code, err := p.c.Exec(p.ctx, []string{"sh", "-c", fetchURL(url)}, nil, "", nil)
	if err != nil {
		p.t.Fatalf("exec for %s: %v", url, err)
	}
	return code == 0, fmt.Sprintf("exit %d, output %q, stderr %q", code, strings.TrimSpace(string(o)), strings.TrimSpace(string(e)))
}

// TestDockerNetworkAllowReachesItsHostsOnly makes a place on an allow network that
// names proxy.golang.org, behind the egress sidecar, and checks on real docker that
// it reaches that host and not example.com.
func TestDockerNetworkAllowReachesItsHostsOnly(t *testing.T) {
	p := newRealPlace(t, func(o *DockerOptions) {
		o.Networks = []string{string(container.NetworkNone), string(container.NetworkAllow)}
		o.PlaceProxy = &container.ProxySidecar{Binary: egressProxy(t)}
	})
	p.make(agentworkspace.MakeRequest{Network: &agentworkspace.PlaceNetwork{Mode: string(container.NetworkAllow), Hosts: []string{"proxy.golang.org"}}})

	if ok, why := p.reaches("https://proxy.golang.org/"); !ok {
		t.Errorf("the allow place does not reach proxy.golang.org: %s", why)
	}
	if ok, why := p.reaches("https://example.com/"); ok {
		t.Errorf("the allow place reaches example.com, which it does not name: %s", why)
	}
}

// TestDockerNetworkNoneReachesNothing makes a place on the default network, none,
// and checks on real docker that it reaches neither host.
func TestDockerNetworkNoneReachesNothing(t *testing.T) {
	p := newRealPlace(t, nil)
	p.make(agentworkspace.MakeRequest{Network: &agentworkspace.PlaceNetwork{Mode: string(container.NetworkNone)}})

	if ok, why := p.reaches("https://proxy.golang.org/"); ok {
		t.Errorf("the none place reaches proxy.golang.org: %s", why)
	}
	if ok, why := p.reaches("https://example.com/"); ok {
		t.Errorf("the none place reaches example.com: %s", why)
	}
}
