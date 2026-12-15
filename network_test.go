package agentworkspace

import (
	"fmt"
	"strings"
	"testing"
)

// TestPlaceNetworkCheck: a request's network checks as the proxy's allow list
// takes its hosts. A nil network is the maker's default, so it checks.
func TestPlaceNetworkCheck(t *testing.T) {
	many := make([]string, MaxPlaceHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example.com", i)
	}
	tests := []struct {
		name string
		net  *PlaceNetwork
		want string // "" when the request checks; else a part of the refusal
	}{
		{name: "nil takes the default", net: nil},
		{name: "none", net: &PlaceNetwork{Mode: "none"}},
		{name: "one host", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"proxy.golang.org"}}},
		{name: "a wildcard and a port", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"*.example.com", "api.example.com:443"}}},
		{name: "* alone", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"*"}}},
		{name: "the most hosts", net: &PlaceNetwork{Mode: "allow", Hosts: many[:MaxPlaceHosts]}},
		{name: "a mode that is not one", net: &PlaceNetwork{Mode: "host"}, want: "is not none or allow"},
		{name: "none that names hosts", net: &PlaceNetwork{Mode: "none", Hosts: []string{"example.com"}}, want: "which only mode allow may"},
		{name: "allow with no hosts", net: &PlaceNetwork{Mode: "allow"}, want: "names no hosts"},
		{name: "a host listed twice", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"a.example.com", "a.example.com"}}, want: "listed twice"},
		{name: "too many hosts", net: &PlaceNetwork{Mode: "allow", Hosts: many}, want: "over the 256"},
		{name: "a scheme", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"https://example.com"}}, want: "network host"},
		{name: "a path", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"example.com/x"}}, want: "network host"},
		{name: "an empty host", net: &PlaceNetwork{Mode: "allow", Hosts: []string{""}}, want: "an empty host name"},
		{name: "a wildcard with no name", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"*."}}, want: "an empty host name"},
		{name: "a * in the middle", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"a.*.com"}}, want: "network host"},
		{name: "a bare label", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"localhost"}}, want: "no dot"},
		{name: "an address", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"10.0.0.1"}}, want: "an address"},
		{name: "* with a port", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"*:443"}}, want: "names no port"},
		{name: "port 0", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"example.com:0"}}, want: "not 1 to 65535"},
		{name: "a port with a leading zero", net: &PlaceNetwork{Mode: "allow", Hosts: []string{"example.com:080"}}, want: "not 1 to 65535"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := MakeRequest{Location: "/work/repo", Image: "img", Network: tt.net}
			err := req.Check()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Check refused a valid network: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Check = %v, want a refusal naming %q", err, tt.want)
			}
		})
	}
}
