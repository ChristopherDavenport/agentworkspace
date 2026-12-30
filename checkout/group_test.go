package checkout

import (
	"context"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

func TestPlaceGroup(t *testing.T) {
	g := &agentworkspace.PlaceGroup{Name: "site", Member: "web"}
	one, two := &DockerMaker{o: DockerOptions{Groups: true}, groupScope: "111111111111"}, &DockerMaker{o: DockerOptions{Groups: true}, groupScope: "222222222222"}
	a, err := one.placeGroup(g, agentworkspace.RuntimeRunc)
	if err != nil {
		t.Fatal(err)
	}
	b, err := two.placeGroup(g, agentworkspace.RuntimeRunc)
	if err != nil {
		t.Fatal(err)
	}
	if a.Network == b.Network {
		t.Errorf("two makers' groups of one name share the network %s", a.Network)
	}
	if none, err := one.placeGroup(nil, agentworkspace.RuntimeRunsc); none != nil || err != nil {
		t.Errorf("no group = %v, %v", none, err)
	}
	if _, err := one.placeGroup(g, agentworkspace.RuntimeRunsc); err == nil || !strings.Contains(err.Error(), "needs the runtime runc") {
		t.Errorf("runsc: %v", err)
	}
	if _, err := (&DockerMaker{}).placeGroup(g, agentworkspace.RuntimeRunc); err == nil || !strings.Contains(err.Error(), "allows no groups") {
		t.Errorf("a maker with groups off: %v", err)
	}
}

// A place that was in a group is in none once it is reopened, whether it was rested or its
// holder died: its statement and its record say so. What docker does is the docker tests'.
func TestAReopenedPlaceIsInNoGroup(t *testing.T) {
	ctx := context.Background()
	for name, leave := range map[string]func(*testing.T, *deriveFixture, string){
		"rested": func(t *testing.T, f *deriveFixture, id string) {
			if err := f.m.Rest(ctx, id); err != nil {
				t.Fatal(err)
			}
		},
		"left by a holder that died": func(t *testing.T, f *deriveFixture, id string) { orphan(t, f.m, id) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeriveFixture(t)
			id := f.derivedChild(t)
			mustUpdate(t, f.childDir(id), func(m *Manifest) {
				m.Group = &container.Group{Network: container.GroupNetworkName("111111111111", "site"), Name: "site", Member: "web"}
				m.Recorded.Place.Network.Mode = agentworkspace.NetworkInternal
			})
			leave(t, f, id)
			made, err := f.m.Reopen(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			mf := mustManifest(t, f.childDir(id))
			if made.Place.Network.Mode != agentworkspace.NetworkNone || mf.Group != nil || mf.Recorded.Place.Network.Mode != agentworkspace.NetworkNone {
				t.Errorf("reopened: network %q, recorded group %v and network %q", made.Place.Network.Mode, mf.Group, mf.Recorded.Place.Network.Mode)
			}
		})
	}
}
