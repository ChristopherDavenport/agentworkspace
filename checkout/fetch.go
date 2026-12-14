package checkout

// The docker maker's fetch: the places' ecosystems, and the bring-back of an
// ecosystem's files into a clone. Fetch itself is in place.go; this file holds
// its parts. The design is docs/checkout.md, Fetch.

import (
	"fmt"
	"slices"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// ecosystemNamed is the ecosystem of the maker's config with the name, or nil.
func (m *DockerMaker) ecosystemNamed(name string) ecosystem.Ecosystem {
	for _, e := range m.o.Ecosystems {
		if e.Name() == name {
			return e
		}
	}
	return nil
}

// fetchHostsFor checks that each named ecosystem is in the maker's config and
// can fetch, and returns the hosts each one's fetch may reach, from the config
// alone: its request with no packages added, dependencies of the project root.
// A name the config does not hold, or an ecosystem with no fetch to run, is an
// error that Make returns before anything is made. With no names, it returns
// nil.
func (m *DockerMaker) fetchHostsFor(names []string) (map[string][]string, error) {
	var hosts map[string][]string
	for _, n := range names {
		eco := m.ecosystemNamed(n)
		if eco == nil {
			return nil, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", n)
		}
		req, err := eco.Dependencies(".", nil)
		if err != nil {
			return nil, fmt.Errorf("checkout: ecosystem %q cannot fetch: %w", n, err)
		}
		if hosts == nil {
			hosts = map[string][]string{}
		}
		hosts[n] = slices.Clone(req.Hosts)
	}
	return hosts, nil
}
