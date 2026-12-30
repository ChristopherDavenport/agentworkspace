package agentworkspace

import (
	"strings"
	"testing"
)

func TestPlaceGroupCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    PlaceGroup
		want string
	}{
		{"sound", PlaceGroup{Name: "site", Member: "web-1"}, ""},
		{"no group", PlaceGroup{Member: "web"}, "is not a group name"},
		{"long group", PlaceGroup{Name: strings.Repeat("a", MaxGroupName+1), Member: "web"}, "is not a group name"},
		{"group of another form", PlaceGroup{Name: "a.b", Member: "web"}, "is not a group name"},
		{"no member", PlaceGroup{Name: "site"}, "is not a member's name"},
		{"member of another form", PlaceGroup{Name: "site", Member: "web,alias=x"}, "is not a member's name"},
		{"reserved", PlaceGroup{Name: "site", Member: "localhost"}, "the environment's own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for what, err := range map[string]error{
				"a make":   MakeRequest{Location: "/w", Group: &tc.g}.Check(),
				"a derive": DeriveRequest{Group: &tc.g}.Check(),
			} {
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("%s: Check = %v, want %q", what, err, tc.want)
				}
			}
		})
	}
	g := &PlaceGroup{Name: "site", Member: "web"}
	for _, r := range []MakeRequest{{Location: "/w", Mode: ModeRW, Group: g}, {Location: "/w", Persistent: true, Group: g}} {
		if err := r.Check(); err == nil || !strings.Contains(err.Error(), "a group is for a clone-mode place") {
			t.Errorf("Check(%+v) = %v", r, err)
		}
	}
}
