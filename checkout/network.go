package checkout

// The network a place runs on. A request names its network (MakeRequest.Network)
// and the maker allows some modes (DockerOptions.Networks); a place that is made
// on an allow network goes through the maker's egress sidecar (PlaceProxy). A
// rerun's one-shot run is network none whatever the place's network was (rerun.go),
// and a fetch reaches its hosts through its own runner (fetch.go).

import (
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
