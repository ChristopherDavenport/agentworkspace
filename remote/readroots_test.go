package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/workspacetest"
)

// rootedLocal is the read-root layout's workspace, offering its root.
func rootedLocal(t *testing.T) (*agentworkspace.Local, string) {
	t.Helper()
	work, root, _ := workspacetest.ReadRootLayout(t)
	l, err := agentworkspace.NewLocal(work, pathEnv(), agentworkspace.WithReadRoots(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, root
}

// A principal without read is told no roots, and its client reads
// none; the routes refuse it, and a root's routes take no write.
func TestReadRootsTakeRead(t *testing.T) {
	l, root := rootedLocal(t)
	_, base := serve(t, l, WithAuthenticator(grant(map[string]Principal{
		"s": {Name: "s", Scopes: []Scope{ScopeServers}},
		"x": {Name: "x", Scopes: []Scope{ScopeWrite, ScopeExec, ScopeServers}},
		"r": {Name: "r", Scopes: []Scope{ScopeRead}},
	})))
	for _, tok := range []string{"s", "x"} {
		ws := dial(t, base, withToken(tok))
		if got := agentworkspace.ReadRootsOf(ws); got != nil {
			t.Errorf("%s: ReadRoots = %q, want none", tok, got)
		}
		if _, err := ws.(agentworkspace.ReadRooted).ReadRootFS(root); !errors.Is(err, agentworkspace.ErrOutside) {
			t.Errorf("%s: ReadRootFS = %v, want ErrOutside", tok, err)
		}
		q := url.Values{"root": {root}, "path": {"a.txt"}}.Encode()
		for _, route := range []string{"/stat", "/lstat", "/readlink", "/readdir", "/file"} {
			if status, code := raw(t, "GET", base+routeRoots+route+"?"+q, tok, nil); status != http.StatusForbidden {
				t.Errorf("%s: GET %s = %d %s, want 403", tok, route, status, code)
			}
		}
	}
	q := url.Values{"root": {root}, "path": {"a.txt"}}.Encode()
	for _, method := range []string{"PUT", "DELETE"} {
		if status, _ := raw(t, method, base+routeRoots+"/file?"+q, "r", bytes.NewReader([]byte("x"))); status/100 == 2 {
			t.Errorf("%s of a root's file = %d, want a refusal", method, status)
		}
	}
	if status, code := raw(t, "GET", base+routeRoots+"/file?"+url.Values{"root": {"/etc"}, "path": {"passwd"}}.Encode(), "r", nil); code != codeOf(agentworkspace.ErrOutside) {
		t.Errorf("GET of a root not offered = %d %s, want outside", status, code)
	}
}

// codeOf is the wire code of err.
func codeOf(err error) string { return errorOf(err).Code }

// A server from before read roots says none in its info, and its
// client reads none: ReadRootsOf is nil and ReadRootFS refuses.
func TestAServerWithoutReadRootsOffersNone(t *testing.T) {
	l, root := rootedLocal(t)
	h, err := NewHandler(l, WithInsecureNoAuth())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routeInfo {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Error(err)
		}
		delete(m, "readRoots")
		w.Header().Set("Content-Type", jsonType)
		json.NewEncoder(w).Encode(m)
	}))
	t.Cleanup(srv.Close)
	ws := dial(t, srv.URL)
	if got := agentworkspace.ReadRootsOf(ws); got != nil {
		t.Errorf("ReadRoots = %q, want none", got)
	}
	if _, err := ws.(agentworkspace.ReadRooted).ReadRootFS(root); !errors.Is(err, agentworkspace.ErrOutside) {
		t.Errorf("ReadRootFS = %v, want ErrOutside", err)
	}
	// And a workspace with no roots is served as offering none.
	plain, _ := newLocal(t, pathEnv())
	_, base := serve(t, plain, WithInsecureNoAuth())
	if got := agentworkspace.ReadRootsOf(dial(t, base)); got != nil {
		t.Errorf("a plain Local's ReadRoots = %q, want none", got)
	}
}
