package checkout

// The network a place runs on. A request names its network (MakeRequest.Network)
// and the maker allows some modes (DockerOptions.Networks); a place that is made
// on an allow network goes through the maker's egress sidecar (PlaceProxy). A
// rerun's one-shot run is network none whatever the place's network was (rerun.go),
// and a fetch reaches its hosts through its own runner (fetch.go).

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// placeNetwork is the network a request's place runs on: the request's, or none
// when it names none. It is refused, before anything is written, when the maker
// does not allow the mode.
func (m *DockerMaker) placeNetwork(n *agentworkspace.PlaceNetwork) (container.Network, error) {
	mode := container.NetworkNone
	var hosts []string
	if n != nil {
		mode = container.NetworkMode(n.Mode)
		hosts = slices.Clone(n.Hosts)
	}
	if !slices.Contains(m.o.Networks, string(mode)) {
		return container.Network{}, fmt.Errorf("checkout: the request is refused: network %q is not one this maker allows (it allows %s)", mode, strings.Join(m.o.Networks, ", "))
	}
	return container.Network{Mode: mode, Hosts: hosts}, nil
}

// placeProxy is the egress sidecar a place's container goes through: the maker's
// PlaceProxy for an allow network, and none otherwise.
func (m *DockerMaker) placeProxy(n container.Network) *container.ProxySidecar {
	if n.Mode == container.NetworkAllow {
		return m.o.PlaceProxy
	}
	return nil
}

// placeNetworkRecord is the network a place was made on, as the manifest records
// it: the mode, and the hosts an allow network reaches.
func placeNetworkRecord(n container.Network) *agentworkspace.PlaceNetwork {
	return &agentworkspace.PlaceNetwork{Mode: string(n.Mode), Hosts: slices.Clone(n.Hosts)}
}

// placeGroup is the group a request's place joins, or nil when it names none. The network
// is named by this maker's scope, so two makers that use one name share nothing. It is
// refused, before anything is made, when the maker allows no groups, or the runtime is one
// whose places cannot find each other by name.
func (m *DockerMaker) placeGroup(g *agentworkspace.PlaceGroup, rt agentworkspace.Runtime) (*container.Group, error) {
	if g == nil {
		return nil, nil
	}
	if !m.o.Groups {
		return nil, errors.New("checkout: the request is refused: this maker allows no groups")
	}
	if f := agentworkspace.RuntimeFamily(string(rt)); f != agentworkspace.RuntimeRunc {
		return nil, fmt.Errorf("checkout: the request is refused: a group needs the runtime runc, and the place's is %s, under which the members' names do not resolve", rt)
	}
	return &container.Group{Network: container.GroupNetworkName(m.groupScope, g.Name), Name: g.Name, Member: g.Member}, nil
}
