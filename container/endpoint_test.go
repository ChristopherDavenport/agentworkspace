package container

import (
	"context"
	"strings"
	"testing"
)

func TestCheckLocalEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		refused        bool
	}{
		{"socket", "unix:///var/run/docker.sock", false},
		{"named pipe", "npipe:////./pipe/docker_engine", false},
		{"tcp", "tcp://build.example:2376", true},
		{"ssh", "ssh://user@build.example", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{rules: []*rule{{prefix: "context inspect", outs: []string{tc.endpoint + "\n"}}}}
			err := CheckLocalEndpoint(context.Background(), f)
			switch {
			case tc.refused && err == nil:
				t.Fatalf("CheckLocalEndpoint(%s) = nil, want a refusal", tc.endpoint)
			case !tc.refused && err != nil:
				t.Fatalf("CheckLocalEndpoint(%s): %v", tc.endpoint, err)
			case err != nil && strings.Contains(err.Error(), "build.example"):
				t.Fatalf("the refusal names the endpoint's host: %v", err)
			}
		})
	}
}
