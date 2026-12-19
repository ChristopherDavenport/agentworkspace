package agentworkspace

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestServiceStatusJSON(t *testing.T) {
	code := 3
	in := []ServiceStatus{
		{Name: "db", State: ServiceStateReady, Address: "db", Expose: []int{5432}, Image: "postgres:alpine", Starts: 2, Since: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), Health: "ok", Dependents: []string{"worker"}},
		{Name: "x", State: ServiceStateFailed, Address: "x", Image: "x", Starts: 1, ExitCode: &code, OutOfMemory: true},
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"Name"`) || !strings.Contains(string(b), `"out_of_memory":true`) || !strings.Contains(string(b), `"exit_code":3`) {
		t.Errorf("json = %s", b)
	}
	var back []ServiceStatus
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back[0].Since.Equal(in[0].Since) || *back[1].ExitCode != 3 || !slices.Equal(back[0].Expose, []int{5432}) || back[1].State != "failed" {
		t.Errorf("round trip = %+v", back)
	}
	log := ServiceLog{Text: "t", Truncated: true, Next: "n"}
	b, _ = json.Marshal(log)
	var lb ServiceLog
	if err := json.Unmarshal(b, &lb); err != nil || lb != log {
		t.Errorf("log round trip = %+v, %v", lb, err)
	}
}
