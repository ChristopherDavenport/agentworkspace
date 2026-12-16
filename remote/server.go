package remote

// The server half: a workspace served over HTTP.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentworkspace"
)

// Handler serves one workspace over HTTP, every route under /v1 of the
// URL it is mounted at (behind http.StripPrefix when that has a path).
// It is a plain http.Handler: TLS, and the timeouts of the server it is
// mounted on, are the program's, and a server with a ReadTimeout or a
// WriteTimeout cuts the streams (Exec's frames, a process's pipes, a
// wait) short.
//
// Every request is authenticated first, whatever its route, and
// refused without an authenticator unless the handler was made with
// WithInsecureNoAuth: it fails closed. Before that, a request that
// looks like a browser page's is refused in every mode (it carries an
// Origin, or a Sec-Fetch-Site other than same-origin or none: this API
// has no browser clients), and a route that takes a body takes only
// its own type (application/json, or application/octet-stream for a
// file's content and a process's input), which a page cannot send
// without a preflight. Closing the handler ends every session's
// processes and every Exec; the served workspace is the program's to
// close.
type Handler struct {
	ws            agentworkspace.Workspace
	auth          Authenticator
	insecure      bool
	challenge     string // the WWW-Authenticate of a 401, "" for none
	lease         time.Duration
	maxSessions   int
	maxPerOwner   int
	maxProcesses  int
	maxWrite      int64
	maxOutput     int64
	maxDirEntries int
	maxTransfers  int
	mux           *http.ServeMux
	ctx           context.Context // ends with Close, and every Exec with it
	stop          context.CancelFunc
	inflight      sync.WaitGroup // the Execs and process closes Close waits for

	mu       sync.Mutex
	closed   bool
	sessions map[string]*session
	// ending are the sessions out of the table that have not ended yet:
	// their processes hold streams until they have exited, so they
	// count against the bounds of sessions until then.
	ending    map[*session]struct{}
	transfers int // the transfers being served
	// execs are the Execs running under a key, by their principal's
	// Name and the key, each the cancel of its context: the exec cancel
	// route's.
	execs map[execKey]context.CancelFunc
}

// execKey names one Exec running: its principal's Name and its key.
type execKey struct{ owner, key string }

var _ http.Handler = (*Handler)(nil)

// An Option configures NewHandler.
type Option func(*Handler)

// WithAuthenticator resolves each request's principal with a, the
// program's authentication.
func WithAuthenticator(a Authenticator) Option { return func(h *Handler) { h.auth = a } }

// WithChallenge sends value as the WWW-Authenticate header of every 401
// the handler writes: a request the Authenticator refused, one that
// named no principal, every one without an Authenticator, and a served
// workspace's error that is ErrUnauthenticated. value is the program's
// challenge, its scheme and any parameters ("Bearer", or `Bearer
// realm="workspace"`), sent as given. Without it, or with "", a 401
// carries no challenge: the authentication is the program's, and so is
// naming its scheme.
func WithChallenge(value string) Option { return func(h *Handler) { h.challenge = value } }

// WithInsecureNoAuth serves every request, unauthenticated, as a
// principal named "insecure" that holds every scope. For tests, and for
// a program that has decided nothing reaches the handler but itself
// (a loopback listener it alone dials), explicitly. Such a handler
// answers only a request whose Host is a loopback name or address
// (localhost, 127.0.0.0/8, ::1, with any port), so a page that rebinds
// a name of its own to 127.0.0.1 is refused; the browser checks every
// handler makes (no Origin, no cross-site Sec-Fetch-Site, typed bodies)
// keep a page from sending it a request at all.
func WithInsecureNoAuth() Option { return func(h *Handler) { h.insecure = true } }

// WithLease is how long a session lives without a renewal; the default
// is DefaultLease.
func WithLease(d time.Duration) Option { return func(h *Handler) { h.lease = d } }

// WithMaxSessions bounds the sessions open at once; the default is
// DefaultMaxSessions.
func WithMaxSessions(n int) Option { return func(h *Handler) { h.maxSessions = n } }

// WithMaxSessionsPerPrincipal bounds the sessions one principal (by
// Name) has open at once, so that one cannot take every slot; the
// default is DefaultMaxSessionsPerPrincipal.
func WithMaxSessionsPerPrincipal(n int) Option { return func(h *Handler) { h.maxPerOwner = n } }

// WithMaxExecOutputBytes bounds each of the standard output and the
// standard error an Exec without a Command.Stream sends back; the
// default is DefaultMaxExecOutputBytes. Past it the command has run,
// and its Exec is ErrLimit, its output not sent: one whose output may
// be larger gives a Stream. The served workspace's own buffering of
// that output is its own (Local's is not bounded).
func WithMaxExecOutputBytes(n int64) Option { return func(h *Handler) { h.maxOutput = n } }

// WithMaxProcesses bounds the processes open at once in one session, a
// closed one counted until it has exited and its streams have ended
// (one whose standard error was asked for and not streamed, until a
// grace after its exit); the default is DefaultMaxProcesses.
func WithMaxProcesses(n int) Option { return func(h *Handler) { h.maxProcesses = n } }

// WithMaxWriteBytes bounds a WriteFile's data and an Exec's stdin; the
// default is DefaultMaxWriteBytes.
func WithMaxWriteBytes(n int64) Option { return func(h *Handler) { h.maxWrite = n } }

// WithMaxDirEntries bounds one listing: a directory holding more is
// ErrLimit. The default is DefaultMaxDirEntries.
func WithMaxDirEntries(n int) Option { return func(h *Handler) { h.maxDirEntries = n } }

// WithMaxTransfers bounds the transfers served at once: Execs and a
// file's content read or written, each of which holds its request open
// as long as its body streams. One past it is ErrLimit. The sessions'
// own routes (a renewal, a process's start, pipes, wait, signal, cancel
// and close) are bounded by the sessions and their processes, and are
// not counted. The default is DefaultMaxTransfers.
func WithMaxTransfers(n int) Option { return func(h *Handler) { h.maxTransfers = n } }

// NewHandler serves ws. It refuses a nil workspace, a bound that is not
// positive, and both an authenticator and WithInsecureNoAuth.
//
// A program that wraps the handler's http.ResponseWriter (middleware
// that logs or measures) gives the wrapper an Unwrap method returning
// the server's, as http.ResponseController asks: through it the
// handler flushes a stream, and cuts a closed process's streams by
// their deadlines, which keeps what a process holds within its bounds
// whatever its client does.
func NewHandler(ws agentworkspace.Workspace, opts ...Option) (*Handler, error) {
	if ws == nil {
		return nil, errors.New("remote: no workspace to serve")
	}
	h := &Handler{
		ws:            ws,
		lease:         DefaultLease,
		maxSessions:   DefaultMaxSessions,
		maxPerOwner:   DefaultMaxSessionsPerPrincipal,
		maxProcesses:  DefaultMaxProcesses,
		maxWrite:      DefaultMaxWriteBytes,
		maxOutput:     DefaultMaxExecOutputBytes,
		maxDirEntries: DefaultMaxDirEntries,
		maxTransfers:  DefaultMaxTransfers,
		sessions:      map[string]*session{},
		ending:        map[*session]struct{}{},
		execs:         map[execKey]context.CancelFunc{},
	}
	for _, o := range opts {
		if o != nil {
			o(h)
		}
	}
	switch {
	case h.auth != nil && h.insecure:
		return nil, errors.New("remote: an authenticator and WithInsecureNoAuth; choose one")
	case h.lease < time.Millisecond:
		return nil, fmt.Errorf("remote: a lease of %v; at least a millisecond", h.lease)
	case h.maxSessions <= 0 || h.maxPerOwner <= 0 || h.maxProcesses <= 0 || h.maxWrite <= 0 || h.maxOutput <= 0 || h.maxDirEntries <= 0 || h.maxTransfers <= 0:
		return nil, errors.New("remote: a bound that is not positive")
	}
	m := http.NewServeMux()
	// The info route answers a principal that may read or may start the
	// offered servers: one holding servers alone dials too.
	m.HandleFunc("GET "+routeInfo, h.needAny([]Scope{ScopeRead, ScopeServers}, h.info))
	m.HandleFunc("GET "+routeStat, h.need(ScopeRead, h.stat))
	m.HandleFunc("GET "+routeLstat, h.need(ScopeRead, h.lstat))
	m.HandleFunc("GET "+routeReadLink, h.need(ScopeRead, h.readLink))
	m.HandleFunc("GET "+routeReadDir, h.need(ScopeRead, h.readDir))
	m.HandleFunc("GET "+routeFile, h.need(ScopeRead, h.transfer(h.read)))
	m.HandleFunc("PUT "+routeFile, h.need(ScopeWrite, typed(rawType, h.transfer(h.write))))
	m.HandleFunc("DELETE "+routeFile, h.need(ScopeWrite, h.remove))
	m.HandleFunc("POST "+routeExec, h.need(ScopeExec, typed(jsonType, h.transfer(h.exec))))
	m.HandleFunc("POST "+routeExec+"/{key}/cancel", h.need(ScopeExec, typed(jsonType, h.cancelExec)))
	m.HandleFunc("GET "+routeServers, h.need(ScopeServers, h.servers))
	// A read root's reads are the workspace's, through its ReadRootFS;
	// it has no write route.
	for route, f := range map[string]http.HandlerFunc{
		"/stat": h.stat, "/lstat": h.lstat, "/readlink": h.readLink, "/readdir": h.readDir, "/file": h.transfer(h.read),
	} {
		m.HandleFunc("GET "+routeRoots+route, h.need(ScopeRead, h.inRoot(f)))
	}
	m.HandleFunc("POST "+routeSessions, h.needAny(sessionScopes, typed(jsonType, h.openSession)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/renew", h.needAny(sessionScopes, typed(jsonType, h.renewSession)))
	m.HandleFunc("DELETE "+routeSessions+"/{sid}", h.needAny(sessionScopes, h.closeSession))
	m.HandleFunc("POST "+routeSessions+"/{sid}/processes", h.need(ScopeExec, typed(jsonType, h.start)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/connect", h.need(ScopeExec, typed(jsonType, h.connect)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/servers/{name}/start", h.need(ScopeServers, typed(jsonType, h.startServer)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/processes/{pid}/stdin", h.needAny(sessionScopes, typed(rawType, h.stdin)))
	m.HandleFunc("GET "+routeSessions+"/{sid}/processes/{pid}/stdout", h.needAny(sessionScopes, h.stdout))
	m.HandleFunc("GET "+routeSessions+"/{sid}/processes/{pid}/stderr", h.needAny(sessionScopes, h.stderr))
	m.HandleFunc("GET "+routeSessions+"/{sid}/processes/{pid}/wait", h.needAny(sessionScopes, h.wait))
	m.HandleFunc("POST "+routeSessions+"/{sid}/processes/{pid}/signal", h.needAny(sessionScopes, typed(jsonType, h.signal)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/processes/{pid}/cancel", h.needAny(sessionScopes, typed(jsonType, h.cancel)))
	m.HandleFunc("POST "+routeSessions+"/{sid}/processes/{pid}/resize", h.needAny(sessionScopes, typed(jsonType, h.resize)))
	m.HandleFunc("DELETE "+routeSessions+"/{sid}/processes/{pid}", h.needAny(sessionScopes, h.closeProcess))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, wireError{Code: codeNotExist, Message: "no such route"})
	})
	h.mux = m
	h.ctx, h.stop = context.WithCancel(context.Background())
	return h, nil
}

// ServeHTTP refuses r if it looks like a browser page's, authenticates
// it, whatever its route, and serves it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if why := h.fromBrowser(r); why != "" {
		writeError(w, wireError{Code: codeForbidden, Message: "remote: " + why})
		return
	}
	var p Principal
	switch {
	case h.insecure:
		p = Principal{Name: "insecure", Scopes: allScopes()}
	case h.auth == nil:
		h.unauthenticated(w, "no authenticator is configured")
		return
	default:
		var err error
		if p, err = h.auth(r); err != nil {
			h.unauthenticated(w, "unauthenticated")
			return
		}
		if p.Name == "" {
			// The name is what keeps one principal's sessions from
			// another's.
			h.unauthenticated(w, "the authenticator named no principal")
			return
		}
	}
	h.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
}

// fromBrowser says why r looks like a browser page's request, or "".
// Nothing but a program is a client of this API, and a program sends no
// Origin; a page's request carries one, or a Sec-Fetch-Site naming
// another site. An insecure handler answers a loopback Host alone, so
// that a name rebound to 127.0.0.1 is refused too.
func (h *Handler) fromBrowser(r *http.Request) string {
	if len(r.Header.Values("Origin")) > 0 {
		return "a request with an Origin is refused: this API has no browser clients"
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return "a cross-site request is refused"
	}
	if h.insecure && !loopback(r.Host) {
		return "a handler without authentication answers only a loopback Host"
	}
	return ""
}

// loopback reports whether host, with or without a port, is localhost
// or a loopback address.
func loopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// The types of the bodies the routes take.
const (
	jsonType = "application/json"
	rawType  = "application/octet-stream"
)

// typed serves f a request whose body is of type want, its parameters
// aside, and refuses any other: a browser page cannot send either type
// without a preflight, which nothing here answers.
func typed(want string, f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != want {
			writeError(w, wireError{Code: codeMediaType, Message: "the body must be " + want})
			return
		}
		f(w, r)
	}
}

func (h *Handler) unauthenticated(w http.ResponseWriter, msg string) {
	h.refuse(w, wireError{Code: codeUnauthenticated, Message: "remote: " + msg})
}

// refuse answers e, with the program's challenge (WithChallenge) when
// it is a 401.
func (h *Handler) refuse(w http.ResponseWriter, e wireError) {
	if h.challenge != "" && statusOf(e.Code) == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", h.challenge)
	}
	writeError(w, e)
}

// Close ends every session, and every process each started, and every
// Exec in flight, and refuses every request after; it returns once they
// have all ended, with everything they started. It does not close the
// served workspace.
func (h *Handler) Close() error {
	h.stop()
	h.mu.Lock()
	h.closed = true
	all := make([]*session, 0, len(h.sessions))
	for id, s := range h.sessions {
		all = append(all, s)
		s.gone = true
		s.timer.Stop()
		delete(h.sessions, id)
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Go(s.end)
	}
	wg.Wait()
	h.inflight.Wait()
	return nil
}

// track counts a request Close waits for, and refuses one once Close
// has begun: done ends it.
func (h *Handler) track() (done func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	h.inflight.Add(1)
	return h.inflight.Done, true
}

func (h *Handler) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// Lease is how long a session lives without a renewal: WithLease's, or
// DefaultLease.
func (h *Handler) Lease() time.Duration { return h.lease }

// Bounds are a Handler's bounds, each its option's or its default: what
// a program that serves the handler over a wire of its own checks that
// wire's limits against (tunnel does, against its streams). The lease
// is Lease's, and the bounds no option changes (MaxRequestBytes,
// StderrBytes, MaxReplyBytes, MaxErrorBytes) are constants, not
// repeated here.
type Bounds struct {
	MaxSessions             int   // WithMaxSessions
	MaxSessionsPerPrincipal int   // WithMaxSessionsPerPrincipal
	MaxProcesses            int   // WithMaxProcesses, in one session
	MaxTransfers            int   // WithMaxTransfers
	MaxWriteBytes           int64 // WithMaxWriteBytes
	MaxExecOutputBytes      int64 // WithMaxExecOutputBytes
	MaxDirEntries           int   // WithMaxDirEntries
}

// Bounds are the bounds h was made with.
func (h *Handler) Bounds() Bounds {
	return Bounds{
		MaxSessions:             h.maxSessions,
		MaxSessionsPerPrincipal: h.maxPerOwner,
		MaxProcesses:            h.maxProcesses,
		MaxTransfers:            h.maxTransfers,
		MaxWriteBytes:           h.maxWrite,
		MaxExecOutputBytes:      h.maxOutput,
		MaxDirEntries:           h.maxDirEntries,
	}
}

// transfer serves f as one of the transfers WithMaxTransfers bounds,
// refusing (and answering) one past the bound.
func (h *Handler) transfer(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		if h.transfers >= h.maxTransfers {
			h.mu.Unlock()
			writeError(w, wireError{Code: codeLimit, Message: fmt.Sprintf("%d transfers are being served, the most there may be at once", h.maxTransfers)})
			return
		}
		h.transfers++
		h.mu.Unlock()
		defer func() {
			h.mu.Lock()
			h.transfers--
			h.mu.Unlock()
		}()
		f(w, r)
	}
}

// sessionScopes are the scopes a session's routes take, either one: a
// process's routes then take the scope it was started under.
var sessionScopes = []Scope{ScopeExec, ScopeServers}

// need serves f to a principal holding s, on a handler not closed.
func (h *Handler) need(s Scope, f http.HandlerFunc) http.HandlerFunc {
	return h.needAny([]Scope{s}, f)
}

// needAny serves f to a principal holding any of scopes, on a handler
// not closed.
func (h *Handler) needAny(scopes []Scope, f http.HandlerFunc) http.HandlerFunc {
	names := make([]string, len(scopes))
	for i, s := range scopes {
		names[i] = "the " + string(s)
	}
	refusal := "remote: the principal lacks " + strings.Join(names, " or ") + " scope"
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalOf(r)
		if !slices.ContainsFunc(scopes, p.Has) {
			writeError(w, wireError{Code: codeForbidden, Message: refusal})
			return
		}
		if h.isClosed() {
			writeError(w, wireError{Code: codeClosed, Message: "the server is closed"})
			return
		}
		f(w, r)
	}
}

func writeError(w http.ResponseWriter, e wireError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusOf(e.Code))
	_ = json.NewEncoder(w).Encode(errorReply{Error: e})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers err, the served workspace's, as the wire carries it.
func (h *Handler) fail(w http.ResponseWriter, err error) { h.refuse(w, errorOf(err)) }

// decode reads r's JSON body into v, at most max bytes, and answers the
// refusal itself when it cannot.
func decode(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, max)).Decode(v)
	var tooBig *http.MaxBytesError
	switch {
	case err == nil:
		return true
	case errors.As(err, &tooBig):
		writeError(w, wireError{Code: codeLimit, Message: fmt.Sprintf("the body is over the %d-byte bound", max)})
	default:
		writeError(w, wireError{Code: codeInvalid, Message: "the body is not JSON of the route's shape"})
	}
	return false
}

// info describes the served workspace to r's principal: its root and
// descriptor, the bounds, and what this principal may do there (start
// processes, start offered servers); the environment only to one
// holding exec. It answers read or servers, so a principal holding
// servers alone learns nothing it may not know: to one without read,
// the root, and the served descriptor's, are their last element alone,
// not a path on the host, and the served descriptor names no host.
func (h *Handler) info(w http.ResponseWriter, r *http.Request) {
	p := principalOf(r)
	root, served := h.ws.Root(), descriptorOf(h.ws.Descriptor())
	if !p.Has(ScopeRead) {
		root, served.Root, served.Host = withheld(root), withheld(served.Root), ""
	}
	_, start := h.ws.(agentworkspace.Starter)
	_, servers := h.ws.(agentworkspace.ServerProvider)
	_, links := h.ws.FS().(fs.ReadLinkFS)
	reply := infoReply{
		Root:    root,
		Served:  served,
		Start:   start && p.Has(ScopeExec),
		Servers: servers && p.Has(ScopeServers),
		Links:   links,
		Scopes:  p.Scopes,
		Limits: limits{
			LeaseMs:        h.lease.Milliseconds(),
			MaxProcesses:   h.maxProcesses,
			MaxWriteBytes:  h.maxWrite,
			MaxOutputBytes: h.maxOutput,
			MaxDirEntries:  h.maxDirEntries,
		},
	}
	if p.Has(ScopeExec) {
		reply.Env = h.ws.Env()
	}
	reply.Reach = string(agentworkspace.ReachOf(h.ws))
	_, connect := h.ws.(agentworkspace.Connector)
	reply.Connect = connect && p.Has(ScopeExec)
	if rr, ok := h.ws.(agentworkspace.ReadRooted); ok && p.Has(ScopeRead) {
		for _, d := range rr.ReadRoots() {
			fsys, err := rr.ReadRootFS(d)
			if err != nil {
				continue // not one it can serve now
			}
			_, links := fsys.(fs.ReadLinkFS)
			reply.ReadRoots = append(reply.ReadRoots, readRoot{Dir: d, Links: links})
		}
	}
	writeJSON(w, reply)
}

// rootFS is the context key of the read root's FS a request under
// routeRoots reads.
type rootFS struct{}

// inRoot runs f on the read root the query's root names, through the
// served workspace's ReadRootFS, which keeps the name inside it: a
// root it does not offer, or a workspace that offers none, is
// agentworkspace.ErrOutside.
func (h *Handler) inRoot(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		roots := r.URL.Query()["root"]
		if len(roots) != 1 {
			writeError(w, wireError{Code: codeInvalid, Message: "want one root"})
			return
		}
		rr, ok := h.ws.(agentworkspace.ReadRooted)
		if !ok {
			h.fail(w, fmt.Errorf("%w: the workspace offers no read roots", agentworkspace.ErrOutside))
			return
		}
		fsys, err := rr.ReadRootFS(roots[0])
		if err != nil {
			h.fail(w, err)
			return
		}
		f(w, r.WithContext(context.WithValue(r.Context(), rootFS{}, fsys)))
	}
}

// fsys is what r reads: a read root's FS under routeRoots, and the
// served workspace's otherwise.
func (h *Handler) fsys(r *http.Request) fs.FS {
	if f, ok := r.Context().Value(rootFS{}).(fs.FS); ok {
		return f
	}
	return h.ws.FS()
}

// withheld is what the info route says of a root it does not tell: its
// last element, which is no path and which a client takes as the root
// withheld (an older client dials only with a root that is not empty),
// and "." for a root whose last element is the absolute "/".
func withheld(root string) string {
	if b := filepath.Base(root); !filepath.IsAbs(b) {
		return b
	}
	return "."
}

// name is r's one path, refused (and answered) when it is not a name
// in the workspace, whatever the served FS would make of it.
func name(w http.ResponseWriter, r *http.Request, op string) (string, bool) {
	names := r.URL.Query()["path"]
	if len(names) != 1 {
		writeError(w, wireError{Code: codeInvalid, Message: "want one path"})
		return "", false
	}
	if err := valid(op, names[0]); err != nil {
		writeError(w, errorOf(err))
		return "", false
	}
	return names[0], true
}

func (h *Handler) stat(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "stat")
	if !ok {
		return
	}
	fi, err := fs.Stat(h.fsys(r), n)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, infoOf(fi))
}

// links is the served FS as an fs.ReadLinkFS, refused (and answered)
// as errors.ErrUnsupported when it cannot read links.
func (h *Handler) links(w http.ResponseWriter, r *http.Request) (fs.ReadLinkFS, bool) {
	l, ok := h.fsys(r).(fs.ReadLinkFS)
	if !ok {
		h.fail(w, fmt.Errorf("the workspace's file system cannot read links: %w", errors.ErrUnsupported))
	}
	return l, ok
}

func (h *Handler) lstat(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "lstat")
	if !ok {
		return
	}
	l, ok := h.links(w, r)
	if !ok {
		return
	}
	fi, err := l.Lstat(n)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, infoOf(fi))
}

func (h *Handler) readLink(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "readlink")
	if !ok {
		return
	}
	l, ok := h.links(w, r)
	if !ok {
		return
	}
	t, err := l.ReadLink(n)
	if err != nil {
		h.fail(w, err)
		return
	}
	reply := linkReply{Target: t}
	if !utf8.ValidString(t) {
		reply = linkReply{Raw: []byte(t)}
	}
	writeJSON(w, reply)
}

func (h *Handler) readDir(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "readdir")
	if !ok {
		return
	}
	es, err := h.list(h.fsys(r), n)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(es) > h.maxDirEntries {
		writeError(w, wireError{Code: codeLimit, Message: fmt.Sprintf("%d entries, over the %d a listing gives", len(es), h.maxDirEntries)})
		return
	}
	reply := dirReply{Entries: make([]fileInfo, 0, len(es))}
	for _, e := range es {
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since the listing
		}
		if err != nil {
			h.fail(w, err)
			return
		}
		reply.Entries = append(reply.Entries, infoOf(fi))
	}
	writeJSON(w, reply)
}

// list reads at most one entry past the bound of name's, so a huge
// directory costs no more than the bound to refuse. What is not a
// directory is refused before it is opened, as Local's ReadDir does.
func (h *Handler) list(fsys fs.FS, name string) ([]fs.DirEntry, error) {
	fi, err := fs.Stat(fsys, name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: syscall.ENOTDIR}
	}
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return fs.ReadDir(fsys, name)
	}
	es, err := d.ReadDir(h.maxDirEntries + 1)
	if err == io.EOF {
		err = nil
	}
	return es, err
}

// read streams a regular file's content. What is opened is checked, so
// a FIFO or a device in the file's place is refused, not read, and the
// open does not block on one when the served FS's does not.
func (h *Handler) read(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "read")
	if !ok {
		return
	}
	f, err := h.fsys(r).Open(n)
	if err != nil {
		h.fail(w, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		h.fail(w, err)
		return
	}
	if !fi.Mode().IsRegular() {
		// The server's own words, of the name asked for.
		writeError(w, wireError{Code: codeOther, Message: bounded(n + " is not a regular file")})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		// Cut short, so the client reads a truncated stream as one and
		// not as the end of the file.
		panic(http.ErrAbortHandler)
	}
}

func (h *Handler) write(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "write")
	if !ok {
		return
	}
	perm, err := strconv.ParseUint(r.URL.Query().Get("perm"), 10, 32)
	if err != nil {
		writeError(w, wireError{Code: codeInvalid, Message: "perm is not a file mode"})
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxWrite))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, wireError{Code: codeLimit, Message: fmt.Sprintf("a write over the %d-byte bound", h.maxWrite)})
		return
	case err != nil:
		writeError(w, wireError{Code: codeOther, Message: "the body could not be read"})
		return
	}
	// The permission bits alone: setuid, setgid and sticky would let a
	// principal that may write but not run hand out privilege.
	if err := h.ws.WriteFile(r.Context(), n, data, fs.FileMode(perm)&fs.ModePerm); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) remove(w http.ResponseWriter, r *http.Request) {
	n, ok := name(w, r, "remove")
	if !ok {
		return
	}
	if err := h.ws.Remove(r.Context(), n); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// exec runs one command under the request's context, so a client that
// goes ends it and everything it started, as does the handler's Close,
// and answers in NDJSON frames: Command.Stream's output as it arrives,
// when the client asked for it, then the Output or the error. A request
// with a key can be ended by the exec cancel route instead, as its
// context's end ends it, and is answered with the Output an interrupted
// command gives: the client that cancels reads it, where one that hangs
// up gets nothing. The reply's header is sent once the key is taken, so
// a client that has it knows a cancel will find the command.
func (h *Handler) exec(w http.ResponseWriter, r *http.Request) {
	done, ok := h.track()
	if !ok {
		writeError(w, wireError{Code: codeClosed, Message: "the server is closed"})
		return
	}
	defer done()
	var req execRequest
	if !decode(w, r, b64(h.maxWrite)+MaxRequestBytes, &req) {
		return
	}
	if int64(len(req.Stdin)) > h.maxWrite {
		writeError(w, wireError{Code: codeLimit, Message: fmt.Sprintf("stdin over the %d-byte bound", h.maxWrite)})
		return
	}
	if !validTimeout(w, req.TimeoutMs) {
		return
	}
	if req.Key != "" && !validKey(req.Key) {
		writeError(w, wireError{Code: codeInvalid, Message: "a key that cannot name an exec"})
		return
	}
	cmd := agentworkspace.Command{
		Args:    req.Args,
		Dir:     req.Dir,
		Env:     req.Env,
		Stdin:   req.Stdin,
		Timeout: time.Duration(req.TimeoutMs) * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()
	// ended frees the key, once: before the last frame, so a client that has read
	// it finds the key free, and on a panic.
	ended := func() {}
	if req.Key != "" {
		k := execKey{principalOf(r).Name, req.Key}
		h.mu.Lock()
		_, taken := h.execs[k]
		if !taken {
			h.execs[k] = cancel
		}
		h.mu.Unlock()
		if taken {
			writeError(w, wireError{Code: codeInvalid, Message: "an exec is running under that key"})
			return
		}
		ended = sync.OnceFunc(func() {
			h.mu.Lock()
			delete(h.execs, k)
			h.mu.Unlock()
		})
		defer ended()
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	fr := &frames{enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
	if req.Key != "" {
		// The header says the key is taken.
		w.WriteHeader(http.StatusOK)
		fr.flush()
	}
	if req.Stream {
		cmd.Stream = fr
	}
	out, err := h.ws.Exec(ctx, cmd)
	ended()
	// Output held past the wait for it is the output so far, and its
	// kind beside it in the same frame.
	cut := err != nil && out != nil && errors.Is(err, agentworkspace.ErrCutShort)
	if err != nil && !cut && (out == nil || !out.Interrupted) {
		e := errorOf(err)
		fr.send(execFrame{Error: &e})
		return
	}
	if n := int64(max(len(out.Stdout), len(out.Stderr))); n > h.maxOutput {
		fr.send(execFrame{Error: &wireError{Code: codeLimit, Message: fmt.Sprintf(
			"the command exited with status %d, but its output is %d bytes, over the %d an Exec without a Stream gives back; give it a Stream",
			out.ExitCode, n, h.maxOutput)}})
		return
	}
	last := execFrame{Output: &execOutput{Stdout: out.Stdout, Stderr: out.Stderr, ExitCode: out.ExitCode, TimedOut: out.TimedOut, Interrupted: out.Interrupted}}
	if cut {
		e := errorOf(err)
		last.Error = &e
	}
	fr.send(last)
}

// cancelExec ends the Exec r's principal runs under the route's key as
// its context's end would: the command and what it started are ended,
// and the Exec's reply carries the Output so far. An Exec that has
// ended, or that is another principal's, is no_process.
func (h *Handler) cancelExec(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decode(w, r, MaxRequestBytes, &req) {
		return
	}
	h.mu.Lock()
	cancel := h.execs[execKey{principalOf(r).Name, r.PathValue("key")}]
	h.mu.Unlock()
	if cancel == nil {
		writeError(w, wireError{Code: codeNoProcess, Message: "no exec of this principal runs under that key"})
		return
	}
	cancel()
	w.WriteHeader(http.StatusNoContent)
}

// frames writes Exec's frames, each flushed as it is written. Its Write
// is Command.Stream's: one data frame per write.
type frames struct {
	mu  sync.Mutex
	enc *json.Encoder
	rc  *http.ResponseController
	err error
}

// flush sends what is written so far: the header, before any frame.
func (f *frames) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = f.rc.Flush()
	}
}

func (f *frames) send(fr execFrame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.err = f.enc.Encode(fr); f.err == nil {
		f.err = f.rc.Flush()
	}
	return f.err
}

// Write sends p in frames of at most frameChunk bytes, so that a
// client can bound a frame whatever size the served workspace writes.
func (f *frames) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(len(p), frameChunk)
		if err := f.send(execFrame{Data: p[:k]}); err != nil {
			return n, err
		}
		n, p = n+k, p[k:]
	}
	return n, nil
}

// validTimeout refuses (and answers) a timeout a time.Duration cannot
// hold, or a negative one.
func validTimeout(w http.ResponseWriter, ms int64) bool {
	if ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		writeError(w, wireError{Code: codeInvalid, Message: "a timeout below zero or past what a duration holds"})
		return false
	}
	return true
}
