package agentworkspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/workspacetest"
)

// Refs are optional: a workspace that is no Reaper cannot end one, and
// a process that is not Durable has none.
func TestRefsAreOptional(t *testing.T) {
	dir, _ := workspacetest.Confined(t)
	l := mustLocal(t, dir)
	m := &mapped{backing: l, dir: l.Root()}
	ref := json.RawMessage(`{"kind":"local-pgid","host":"h","boot":"b","pgid":12,"start":34}`)
	if what, err := agentworkspace.EndRef(context.Background(), m, ref); !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), agentworkspace.KindContainer) {
		t.Errorf("EndRef on a workspace that cannot: %q, %v", what, err)
	}
	if ref, ok := agentworkspace.RefOf(notDurable{}); ok {
		t.Errorf("a ref of a process that is not Durable: %s", ref)
	}
}

// notDurable is a Process with no Ref.
type notDurable struct{ agentworkspace.Process }
