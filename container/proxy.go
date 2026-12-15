package container

// This file is a container's egress: the allow list an egress proxy takes
// requests by, the address prefixes it never dials, and the proxy itself,
// which a sidecar runs as the container's only way out. It is ported from
// dax's internal/box/proxy.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ProxyPort is the port an egress proxy listens on by default.
const ProxyPort = "3128"

// ProxyRules are what an egress proxy takes requests by. Allow lists the
// entries it takes requests for: a host name, *.domain for every name below
// domain (not domain itself), or the single entry * for any name, each with an
// optional :port (1 to 65535). An entry with no port takes ports 80 and 443
// only; one with a port takes that port alone, so host:8443 takes port 8443 of
// host and no other port. *:port is refused, and *.domain:port is the names
// below domain on that port. An empty Allow refuses every request. Deny lists
// address prefixes the proxy never dials, on top of the addresses it always
// refuses (not public unicast ones). The sidecar's rules also deny this
// machine's own addresses (HostAddresses), which startEgress adds, since a name
// that resolves to one of them would otherwise reach the docker host.
type ProxyRules struct {
	Allow []string       `json:"allow"`
	Deny  []netip.Prefix `json:"deny,omitempty"`
}

// allows reports whether r takes a request for host on port: some entry of
// Allow names host and takes port (see portTaken). host is a name in lower case
// as the request spelled it. An entry other than * names a host only when the
// host is made of host-name bytes, so a host with a zone (its '%') is taken by
// no such entry. * takes a host name, or an address with no zone: a zone names
// an interface of this machine, which no rule opens.
func (r ProxyRules) allows(host, port string) bool {
	return r.match(host, port, true)
}

// takesHost is allows with any port: whether some entry of Allow names host at
// all, so a refusal can say the port alone is the trouble.
func (r ProxyRules) takesHost(host string) bool {
	return r.match(host, "", false)
}

// match is the test allows and takesHost share. With checkPort, an entry must
// take port too.
func (r ProxyRules) match(host, port string, checkPort bool) bool {
	named := hostName(host)
	for _, a := range r.Allow {
		name, entryPort, hasPort := splitEntry(strings.ToLower(a))
		if checkPort && !portTaken(entryPort, hasPort, port) {
			continue
		}
		switch d, wild := strings.CutPrefix(name, "*."); {
		case name == "*":
			if anyHost(host) {
				return true
			}
		case !named:
		case wild:
			if strings.HasSuffix(host, "."+d) {
				return true
			}
		case host == name:
			return true
		}
	}
	return false
}

// splitEntry splits an Allow entry into its host pattern and its port: the text
// before its colon and after it. hasPort says there is a colon at all.
func splitEntry(s string) (name, port string, hasPort bool) {
	return strings.Cut(s, ":")
}

// portTaken reports whether an entry takes port: the entry's own port when it
// names one, and 80 or 443 when it names none.
func portTaken(entryPort string, hasPort bool, port string) bool {
	if hasPort {
		return port == entryPort
	}
	return port == "80" || port == "443"
}

// anyHost reports whether * takes host, as SplitHostPort gave it: an address,
// bracketed in the request and so unbracketed here, with no zone, or a host name.
func anyHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	return hostName(host)
}

// hostName reports whether s is made of host-name bytes only, with no empty
// label: the form a host takes when an entry can name it.
func hostName(s string) bool {
	if s == "" || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHostByte(s[i]) {
			return false
		}
	}
	return true
}

// HostAddresses returns every address of this machine's interfaces, each as
// a single-address prefix (a /32 or a /128), unmapped. startEgress calls it on
// the docker host and adds the result to the ProxyRules.Deny it writes, so the
// sidecar's proxy never dials the host's own addresses, its public ones
// included, which blocked does not name.
func HostAddresses() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return out, nil
}

// isHostByte reports whether c may appear in a host name: a letter, a
// digit, '-', '_' or '.'.
func isHostByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
}

// validHostPattern reports whether s is a valid Allow entry: a host name,
// *.name for every name below name, or * alone, each with an optional :port
// (see ProxyRules). * takes every name, so it names no port. It refuses an
// empty entry, a character that is not part of a host name (so a space, a
// scheme's colon, a path, and a * anywhere but a leading *.), a port that is
// not 1 to 65535 in decimal, an address literal, a name with an empty label,
// and a name with no dot in it, such as a bare label or a top-level domain on
// its own.
func validHostPattern(s string) error {
	name, port, hasPort := splitEntry(s)
	if hasPort {
		if name == "*" {
			return errors.New("* takes every name, so it names no port; list the names with their port")
		}
		if err := validPort(port); err != nil {
			return err
		}
	}
	if name == "*" {
		return nil
	}
	name, _ = strings.CutPrefix(name, "*.")
	if name == "" {
		return errors.New("an empty host name")
	}
	for i := 0; i < len(name); i++ {
		if !isHostByte(name[i]) {
			return fmt.Errorf("byte %q is not a letter, digit, '-', '_' or '.' (a scheme, a path, a space or a * out of place)", name[i])
		}
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return errors.New("an address, not a host name")
	}
	if !strings.Contains(name, ".") {
		return errors.New("a name with no dot in it")
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" {
			return errors.New("an empty label")
		}
	}
	return nil
}

// validPort reports whether p is a port a rule may name: 1 to 65535, in decimal
// with no leading zero, so each port has one spelling.
func validPort(p string) error {
	v, err := strconv.ParseUint(p, 10, 16)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != p {
		return fmt.Errorf("port %q is not 1 to 65535 in decimal", p)
	}
	return nil
}

// validRules reports whether every entry of r is one the proxy can use: a
// valid Allow entry, and a valid Deny prefix, written in IPv4 form when it
// names IPv4 addresses.
func validRules(r ProxyRules) error {
	for _, a := range r.Allow {
		if err := validHostPattern(a); err != nil {
			return fmt.Errorf("allow %q: %w", a, err)
		}
	}
	for _, d := range r.Deny {
		if !d.IsValid() {
			return errors.New("deny: an invalid prefix")
		}
		if d.Addr().Is4In6() {
			return fmt.Errorf("deny %s: write the IPv4 prefix, not an IPv4-mapped IPv6 one", d)
		}
	}
	return nil
}

// ReadProxyRules reads the rules file at path. A file that is not there,
// that does not parse, that has a field it does not know or data after its
// object, or that names an entry validHostPattern refuses, gives no rules,
// which refuse every request: the proxy fails closed.
func ReadProxyRules(path string) (ProxyRules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return ProxyRules{}, err
	}
	var r ProxyRules
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return ProxyRules{}, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return ProxyRules{}, fmt.Errorf("%s: data after the rules", path)
	}
	if err := validRules(r); err != nil {
		return ProxyRules{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// WriteProxyRules writes r to path, through a file renamed into place, so
// the proxy never reads half of it and a directory mounted elsewhere sees
// the new file. It refuses rules ReadProxyRules would refuse, and writes
// nothing then.
func WriteProxyRules(path string, r ProxyRules) error {
	if err := validRules(r); err != nil {
		return err
	}
	if r.Allow == nil {
		r.Allow = []string{}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".egress-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// errBlocked is a destination no rule may open: not a public unicast
// address, or one with a zone.
var errBlocked = errors.New("not a public address")

// errDenied is a destination the rules deny: one of ProxyRules.Deny's
// prefixes.
var errDenied = errors.New("denied by the rules")

// blocked reports whether ip is one a proxy never dials: loopback, private
// (RFC 1918, unique local), link-local, shared (CGNAT, 100.64.0.0/10),
// multicast, unspecified, NAT64 (an IPv4 address behind a translator, which
// may be a private one), or otherwise not global unicast.
func blocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() ||
		ip.IsUnspecified() || !ip.IsGlobalUnicast() || cgnat.Contains(ip) || inAny(ip, nat64)
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// nat64 are the prefixes of IPv6 addresses that a NAT64 translator maps to an
// IPv4 one: the well-known prefix (RFC 6052) and the local-use one (RFC 8215).
var nat64 = []netip.Prefix{netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48")}

// inAny reports whether ip lies in one of ps.
func inAny(ip netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// checkDial refuses a connection to an address that is blocked, or that
// one of deny's prefixes holds, on the address dialled. It runs after a
// name was resolved, so a name that resolves to this machine or a private
// network is refused however it was asked for. An address with a zone is
// refused too: the zone names an interface of this machine.
func checkDial(address string, deny []netip.Prefix) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || blocked(ip) {
		return fmt.Errorf("%s: %w", host, errBlocked)
	}
	ip = ip.Unmap()
	for _, d := range deny {
		if d.Contains(ip) {
			return fmt.Errorf("%s: %w", host, errDenied)
		}
	}
	return nil
}

// Proxy is a container's egress proxy: HTTPS through CONNECT and HTTP
// through absolute-URI requests, to the names and ports ProxyRules.Allow
// takes (80 and 443 for an entry that names no port), and never to an address
// that is blocked or that ProxyRules.Deny names. It reads the rules file again
// whenever it changes, so the allow list changes without the proxy being made
// again. It answers GET /healthz for CheckProxy. The sidecar runs it on runc,
// on an egress network beside the container's internal network, so the
// container's only route out is this proxy, which egress.go's sidecar runs for
// each allow container.
type Proxy struct {
	rulesPath string
	logf      func(format string, args ...any)

	// dial is fixed by NewProxy; the package's tests set it, to reach
	// servers on loopback.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	tr   *http.Transport

	mu    sync.Mutex
	stamp string // the rules file's size and time when read
	rules ProxyRules
}

// NewProxy is a Proxy under the rules file at rulesPath, logging each
// refusal through logf. A nil logf logs nothing.
func NewProxy(rulesPath string, logf func(format string, args ...any)) *Proxy {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &Proxy{rulesPath: rulesPath, logf: logf}
	d := &net.Dialer{Timeout: 10 * time.Second, Control: p.control}
	p.dial = d.DialContext
	p.tr = &http.Transport{
		DialContext:           func(ctx context.Context, network, addr string) (net.Conn, error) { return p.dial(ctx, network, addr) },
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: time.Minute,
	}
	return p
}

// control is the dialer's Control: it checks each address a connection is
// made to, under the rules as the file says now.
func (p *Proxy) control(_, address string, _ syscall.RawConn) error {
	return checkDial(address, p.current().Deny)
}

// current is the rules as the file says now. A file that does not read
// gives no rules, which refuse every request.
func (p *Proxy) current() ProxyRules {
	p.mu.Lock()
	defer p.mu.Unlock()
	stamp := "none"
	if fi, err := os.Stat(p.rulesPath); err == nil {
		stamp = fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())
	}
	if stamp != p.stamp || p.stamp == "" {
		r, err := ReadProxyRules(p.rulesPath)
		if err != nil {
			p.logf("egress proxy: rules: %v; nothing is allowed until they read", err)
		}
		p.stamp, p.rules = stamp, r
	}
	return p.rules
}

// hopHeaders are a connection's own, never forwarded.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// dropHop removes the connection's own headers from h: the ones hopHeaders
// names and the ones its Connection header lists.
func dropHop(h http.Header) {
	for _, f := range h.Values("Connection") {
		for _, k := range strings.Split(f, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

// ServeHTTP takes a CONNECT or an absolute-URI request the rules allow and
// answers it through the network, and refuses the rest with 403.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect && !r.URL.IsAbs() {
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
			io.WriteString(w, "ok\n")
			return
		}
		http.Error(w, "egress proxy: send an absolute URL or CONNECT", http.StatusBadRequest)
		return
	}
	hostport := r.Host
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" {
			p.refuse(w, r.URL.Host, fmt.Sprintf("egress proxy: scheme %s: only http here, and https through CONNECT", r.URL.Scheme))
			return
		}
		hostport = r.URL.Host
		if r.URL.Port() == "" {
			hostport = net.JoinHostPort(r.URL.Hostname(), "80")
		}
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		http.Error(w, "egress proxy: "+err.Error(), http.StatusBadRequest)
		return
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	rules := p.current()
	switch {
	case !rules.takesHost(host):
		p.refuse(w, hostport, fmt.Sprintf("egress proxy: %s is not allowed (the allow list takes no entry for it)", host))
		return
	case !rules.allows(host, port):
		p.refuse(w, hostport, fmt.Sprintf("egress proxy: port %s is not allowed for %s: the allow list takes %s on other ports (80 and 443 unless an entry names one)", port, host, host))
		return
	}
	// The destination is the host as checked, lower case, whatever
	// spelling the client sent.
	dest := net.JoinHostPort(host, port)
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, dest)
		return
	}
	p.forward(w, r, dest)
}

// refuse answers 403 with msg and logs it.
func (p *Proxy) refuse(w http.ResponseWriter, dest, msg string) {
	p.logf("egress proxy: refused %s: %s", dest, msg)
	http.Error(w, msg, http.StatusForbidden)
}

// dialFailed answers a request whose destination could not be reached:
// 403 when it is an address no rule may open (not public, or denied), else
// 502.
func (p *Proxy) dialFailed(w http.ResponseWriter, dest string, err error) {
	host, _, _ := net.SplitHostPort(dest)
	switch {
	case errors.Is(err, errBlocked):
		p.refuse(w, dest, fmt.Sprintf("egress proxy: %s is not allowed: it is not a public address (this machine, a private network or a link-local one)", host))
	case errors.Is(err, errDenied):
		p.refuse(w, dest, fmt.Sprintf("egress proxy: %s is not allowed: the rules deny that address", host))
	default:
		http.Error(w, "egress proxy: "+err.Error(), http.StatusBadGateway)
	}
}

// tunnel carries a CONNECT's bytes both ways until either side closes.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, dest string) {
	up, err := p.dial(r.Context(), "tcp", dest)
	if err != nil {
		p.dialFailed(w, dest, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "egress proxy: cannot tunnel", http.StatusInternalServerError)
		return
	}
	down, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		up.Close()
		down.Close()
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		// What the client sent behind the CONNECT is already buffered.
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			up.Write(b)
		}
		io.Copy(up, down)
		closeWrite(up)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(down, up)
		closeWrite(down)
		done <- struct{}{}
	}()
	<-done
	<-done
	up.Close()
	down.Close()
}

// closeWrite half-closes c when it can, so the other side sees its end.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// forward sends an absolute-URI request to dest and copies the answer back,
// without its hop-by-hop headers and without following a redirect.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, dest string) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Host = dest
	dropHop(out.Header)
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		p.dialFailed(w, dest, err)
		return
	}
	defer resp.Body.Close()
	dropHop(resp.Header)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// CheckProxy asks the proxy at addr whether it is up, retrying for a few
// seconds while it starts. It goes to addr directly, whatever proxy the
// environment names.
func CheckProxy(ctx context.Context, addr string) error {
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	c := &http.Client{Timeout: 2 * time.Second, Transport: tr}
	var last error
	for i := 0; i < 25; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("%s answered %s", addr, resp.Status)
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("the egress proxy at %s: %w", addr, last)
}

// ServeProxy serves p at addr until ctx ends.
func ServeProxy(ctx context.Context, addr string, p *Proxy) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ProxyMain is what a program runs from a hidden subcommand of its own
// binary, which the sidecar runs. args are the arguments after the
// subcommand's name. With --check addr it asks the proxy at addr whether it
// is up and returns; otherwise it serves an egress proxy at --listen (by
// default ":"+ProxyPort) under the rules file --rules until ctx ends, and
// logs each refusal to stderr. A nil stderr logs nothing.
func ProxyMain(ctx context.Context, args []string, stderr io.Writer) error {
	if stderr == nil {
		stderr = io.Discard
	}
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":"+ProxyPort, "address to serve on")
	rules := fs.String("rules", "", "the rules file, read again when it changes (required unless --check)")
	check := fs.String("check", "", "ask the proxy at this address whether it is up, and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *check != "" {
		return CheckProxy(ctx, *check)
	}
	if *rules == "" {
		return errors.New("--rules is required")
	}
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }
	fmt.Fprintf(stderr, "egress proxy: serving %s under %s\n", *listen, *rules)
	return ServeProxy(ctx, *listen, NewProxy(*rules, logf))
}
