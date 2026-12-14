package container

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRulesAllows(t *testing.T) {
	allow := ProxyRules{Allow: []string{"proxy.golang.org", "*.githubusercontent.com", "GitHub.com"}}
	for _, tc := range []struct {
		name  string
		rules ProxyRules
		host  string
		want  bool
	}{
		{"an empty list refuses", ProxyRules{}, "proxy.golang.org", false},
		{"* takes any name", ProxyRules{Allow: []string{"*"}}, "anything.example", true},
		{"* takes a name with no dot", ProxyRules{Allow: []string{"*"}}, "localhost", true},
		{"* among other entries", ProxyRules{Allow: []string{"x.test", "*"}}, "y.example", true},
		{"an exact name", allow, "proxy.golang.org", true},
		{"an exact name is not a sibling", allow, "sum.golang.org", false},
		{"an exact name is not a longer one", allow, "evil-proxy.golang.org", false},
		{"an exact name is not a suffix match", allow, "proxy.golang.org.evil.test", false},
		{"*.domain takes a name below", allow, "raw.githubusercontent.com", true},
		{"*.domain takes a deeper name", allow, "a.b.githubusercontent.com", true},
		{"*.domain refuses the apex", allow, "githubusercontent.com", false},
		{"*.domain refuses a name that only ends in it", allow, "evilgithubusercontent.com", false},
		{"an entry in capitals matches the name", allow, "github.com", true},
		{"a zone under a domain is refused", ProxyRules{Allow: []string{"*.allowed.test"}}, "2606:4700:4700::1111%25x.allowed.test", false},
		{"a zone under * is refused", ProxyRules{Allow: []string{"*"}}, "2606:4700:4700::1111%25x.allowed.test", false},
		{"a zone in the address form under * is refused", ProxyRules{Allow: []string{"*"}}, "fe80::1%eth0", false},
		{"an address with no zone under * is taken", ProxyRules{Allow: []string{"*"}}, "2606:4700:4700::1111", true},
		{"an address under a domain is refused", ProxyRules{Allow: []string{"*.allowed.test"}}, "2606:4700:4700::1111", false},
		{"a host with a percent sign is refused by an exact entry", ProxyRules{Allow: []string{"allowed.test"}}, "allowed.test%25x", false},
		{"a host with an empty label is refused under *", ProxyRules{Allow: []string{"*"}}, "a..test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Entries with no port take 443, so the host alone is what these test.
			if got := tc.rules.allows(tc.host, "443"); got != tc.want {
				t.Errorf("%v allows %q = %v, want %v", tc.rules.Allow, tc.host, got, tc.want)
			}
		})
	}
}

// TestRulesAllowsPorts: an entry with no port takes 80 and 443 only, and one with
// a port takes that port alone, for its host or its names below.
func TestRulesAllowsPorts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules ProxyRules
		host  string
		port  string
		want  bool
	}{
		{"a name with no port takes 443", ProxyRules{Allow: []string{"proxy.golang.org"}}, "proxy.golang.org", "443", true},
		{"a name with no port takes 80", ProxyRules{Allow: []string{"proxy.golang.org"}}, "proxy.golang.org", "80", true},
		{"a name with no port refuses 8080", ProxyRules{Allow: []string{"proxy.golang.org"}}, "proxy.golang.org", "8080", false},
		{"a name with a port takes that port", ProxyRules{Allow: []string{"proxy.golang.org:8443"}}, "proxy.golang.org", "8443", true},
		{"a name with a port refuses 443", ProxyRules{Allow: []string{"proxy.golang.org:8443"}}, "proxy.golang.org", "443", false},
		{"a name with a port refuses 80", ProxyRules{Allow: []string{"proxy.golang.org:8443"}}, "proxy.golang.org", "80", false},
		{"a named port is for its host alone", ProxyRules{Allow: []string{"proxy.golang.org:8443"}}, "sum.golang.org", "8443", false},
		{"an entry in capitals keeps its port", ProxyRules{Allow: []string{"Proxy.Golang.org:8443"}}, "proxy.golang.org", "8443", true},
		{"*.domain with a port takes names below on it", ProxyRules{Allow: []string{"*.githubusercontent.com:8080"}}, "raw.githubusercontent.com", "8080", true},
		{"*.domain with a port refuses 443", ProxyRules{Allow: []string{"*.githubusercontent.com:8080"}}, "raw.githubusercontent.com", "443", false},
		{"*.domain with a port refuses its apex", ProxyRules{Allow: []string{"*.githubusercontent.com:8080"}}, "githubusercontent.com", "8080", false},
		{"* takes 80 and 443", ProxyRules{Allow: []string{"*"}}, "anything.example", "80", true},
		{"* refuses 8080", ProxyRules{Allow: []string{"*"}}, "anything.example", "8080", false},
		{"an entry with a port beside one without: each its own", ProxyRules{Allow: []string{"a.test:9000", "a.test"}}, "a.test", "9000", true},
		{"the one without still takes 443 beside it", ProxyRules{Allow: []string{"a.test:9000", "a.test"}}, "a.test", "443", true},
		{"a port that is no entry's is refused beside both", ProxyRules{Allow: []string{"a.test:9000", "a.test"}}, "a.test", "8080", false},
		{"an address under * on a port", ProxyRules{Allow: []string{"*"}}, "2606:4700:4700::1111", "443", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rules.allows(tc.host, tc.port); got != tc.want {
				t.Errorf("%v allows %q on %s = %v, want %v", tc.rules.Allow, tc.host, tc.port, got, tc.want)
			}
		})
	}
}

func TestValidHostPattern(t *testing.T) {
	for _, tc := range []struct {
		entry string
		ok    bool
	}{
		{"proxy.golang.org", true},
		{"GitHub.com", true},
		{"a-b_c.example.com", true},
		{"*", true},
		{"*.githubusercontent.com", true},
		{"", false},
		{"*.", false},
		{"example", false},
		{"localhost", false},
		{"*.com", false},
		{"*.example", false},
		{"**", false},
		{"**.example.com", false},
		{"*example.com", false},
		{"a*.example.com", false},
		{"*.*.example.com", false},
		{"example.*", false},
		{"https://example.com", false},
		{"example.com:443", true},
		{"example.com:8443", true},
		{"*.example.com:8443", true},
		{"example.com:1", true},
		{"example.com:65535", true},
		{"*:443", false},
		{"*:", false},
		{"example.com:", false},
		{"example.com:0", false},
		{"example.com:65536", false},
		{"example.com:04", false},
		{"example.com:+443", false},
		{"example.com:x", false},
		{"example.com:443:1", false},
		{"localhost:443", false},
		{"*.example.com:0", false},
		{"example.com/path", false},
		{"example .com", false},
		{"ex\tample.com", false},
		{"user@example.com", false},
		{"10.0.0.1", false},
		{"*.10.0.0.1", false},
		{"::1", false},
		{"example..com", false},
		{".example.com", false},
		{"example.com.", false},
		{"exämple.com", false},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			err := validHostPattern(tc.entry)
			if (err == nil) != tc.ok {
				t.Errorf("validHostPattern(%q) = %v, want ok %v", tc.entry, err, tc.ok)
			}
		})
	}
}

func TestBlocked(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.8.9.10", true},
		{"::1", true},
		{"10.1.2.3", true},
		{"172.17.0.1", true},
		{"192.168.1.1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"fd00::1", true},
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"0.0.0.0", true},
		{"::", true},
		{"224.0.0.1", true},
		{"255.255.255.255", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:10.0.0.1", true},
		{"64:ff9b::808:808", true},
		{"64:ff9b::", true},
		{"64:ff9b:1::1", true},
		{"64:ff9c::1", false},
		{"8.8.8.8", false},
		{"100.128.0.1", false},
		{"2606:4700:4700::1111", false},
		{"::ffff:8.8.8.8", false},
	} {
		if got := blocked(netip.MustParseAddr(tc.ip)); got != tc.want {
			t.Errorf("blocked(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

// fakeNet is a dialer that sends every destination to the loopback
// server that stands in for it, and records what was dialed.
type fakeNet struct {
	mu     sync.Mutex
	routes map[string]string // host:port -> loopback address
	dialed []string
}

func (n *fakeNet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	n.mu.Lock()
	n.dialed = append(n.dialed, address)
	to, ok := n.routes[address]
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no route to %s", address)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, to)
}

type proxyTest struct {
	rules   string
	proxy   *Proxy
	url     *url.URL
	net     *fakeNet
	logs    []string
	tlsPool *tls.Config
	writes  int
}

// newProxyTest is a proxy under a rules file, in front of a plain HTTP
// server standing in for every host on port 80 and a TLS one for
// example.com:443 (httptest's certificate names example.com).
func newProxyTest(t *testing.T, rules ProxyRules) *proxyTest {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "http://elsewhere.test/", http.StatusFound)
			return
		case "/headers":
			fmt.Fprintf(w, "auth=%q drop=%q keep=%q", r.Header.Get("Proxy-Authorization"), r.Header.Get("X-Drop"), r.Header.Get("X-Keep"))
			return
		}
		w.Header().Set("X-Up", "yes")
		fmt.Fprintf(w, "plain %s %s", r.Host, r.URL.Path)
	}))
	t.Cleanup(up.Close)
	tlsUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "tls %s", r.Host)
	}))
	t.Cleanup(tlsUp.Close)
	pt := &proxyTest{rules: filepath.Join(t.TempDir(), "container", "egress.json")}
	pt.write(t, rules)
	pt.proxy = NewProxy(pt.rules, func(f string, a ...any) { pt.logs = append(pt.logs, fmt.Sprintf(f, a...)) })
	upAddr := up.Listener.Addr().String()
	pt.net = &fakeNet{routes: map[string]string{
		"example.com:443":      tlsUp.Listener.Addr().String(),
		"example.com:80":       upAddr,
		"proxy.golang.org:80":  upAddr,
		"golang.org:80":        upAddr,
		"evil.test:80":         upAddr,
		"a.example.com:80":     upAddr,
		"example.com:8080":     upAddr,
		"elsewhere.test:80":    upAddr,
		"raw.example.org:80":   upAddr,
		"proxy.golang.org:443": tlsUp.Listener.Addr().String(),
	}}
	pt.proxy.dial = pt.net.dial
	srv := httptest.NewServer(pt.proxy)
	t.Cleanup(srv.Close)
	pt.url, _ = url.Parse(srv.URL)
	pt.tlsPool = tlsUp.Client().Transport.(*http.Transport).TLSClientConfig
	return pt
}

// write writes the rules, making sure the file's time moves on, as two
// writes within one tick of a coarse clock might not.
func (pt *proxyTest) write(t *testing.T, r ProxyRules) {
	t.Helper()
	if err := WriteProxyRules(pt.rules, r); err != nil {
		t.Fatal(err)
	}
	pt.writes++
	later := time.Now().Add(time.Duration(pt.writes) * time.Second)
	os.Chtimes(pt.rules, later, later)
}

func (pt *proxyTest) client() *http.Client {
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(pt.url), TLSClientConfig: pt.tlsPool},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 5 * time.Second,
	}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestProxyAllowLists(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rules  ProxyRules
		url    string
		status int
		body   string // a part of the body
	}{
		{"an empty list refuses", ProxyRules{}, "http://example.com/x", 403, "example.com is not allowed"},
		{"an empty list refuses https", ProxyRules{}, "https://example.com/", 0, "Forbidden"},
		{"* takes http", ProxyRules{Allow: []string{"*"}}, "http://evil.test/x", 200, "plain evil.test /x"},
		{"* takes https", ProxyRules{Allow: []string{"*"}}, "https://example.com/", 200, "tls example.com"},
		{"a listed host is taken", ProxyRules{Allow: []string{"proxy.golang.org"}}, "http://proxy.golang.org/m", 200, "plain proxy.golang.org /m"},
		{"a listed host is taken over https", ProxyRules{Allow: []string{"example.com"}}, "https://example.com/", 200, "tls example.com"},
		{"another host is refused", ProxyRules{Allow: []string{"proxy.golang.org"}}, "http://evil.test/", 403, "evil.test is not allowed (the allow list takes no entry for it)"},
		{"another host is refused over https", ProxyRules{Allow: []string{"proxy.golang.org"}}, "https://example.com/", 0, "Forbidden"},
		{"*.domain takes a name below", ProxyRules{Allow: []string{"*.example.com"}}, "http://a.example.com/", 200, "plain a.example.com"},
		{"*.domain refuses the apex", ProxyRules{Allow: []string{"*.example.com"}}, "http://example.com/", 403, "example.com is not allowed"},
		{"a port other than 80 and 443 is refused", ProxyRules{Allow: []string{"*"}}, "http://example.com:8080/", 403, "port 8080 is not allowed"},
		{"a host on the port its entry names is taken", ProxyRules{Allow: []string{"example.com:8080"}}, "http://example.com:8080/x", 200, "plain example.com:8080 /x"},
		{"a host on the port its entry names is refused on 80", ProxyRules{Allow: []string{"example.com:8080"}}, "http://example.com/", 403, "port 80 is not allowed for example.com"},
		{"a host on another port than its entry names is refused", ProxyRules{Allow: []string{"example.com:8080"}}, "http://example.com:8081/", 403, "port 8081 is not allowed"},
		{"a host with a named port is refused over https on 443", ProxyRules{Allow: []string{"example.com:8080"}}, "https://example.com/", 0, "Forbidden"},
		{"a name with no port refuses 8080", ProxyRules{Allow: []string{"example.com"}}, "http://example.com:8080/", 403, "port 8080 is not allowed"},
		{"redirects are not followed", ProxyRules{Allow: []string{"*"}}, "http://example.com/redirect", 302, ""},
		{"an upper case host is taken", ProxyRules{Allow: []string{"proxy.golang.org"}}, "http://PROXY.Golang.ORG/", 200, "plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newProxyTest(t, tc.rules)
			status, body := get(t, pt.client(), tc.url)
			if status != tc.status || !strings.Contains(body, tc.body) {
				t.Errorf("GET %s = %d %q, want %d and %q", tc.url, status, body, tc.status, tc.body)
			}
			if tc.status == 403 || tc.status == 0 {
				if len(pt.logs) != 1 || !strings.Contains(pt.logs[0], "refused") {
					t.Errorf("refusal logs = %q", pt.logs)
				}
				if len(pt.net.dialed) != 0 {
					t.Errorf("a refused request was dialed: %q", pt.net.dialed)
				}
			}
			if tc.status == 302 && len(pt.net.dialed) != 1 {
				t.Errorf("the redirect was followed: %q", pt.net.dialed)
			}
		})
	}
}

func TestProxyRefusalBodyOverConnect(t *testing.T) {
	pt := newProxyTest(t, ProxyRules{Allow: []string{"proxy.golang.org"}})
	conn, err := net.Dial("tcp", pt.url.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(b), "HTTP/1.1 403") || !strings.Contains(string(b), "example.com is not allowed (the allow list takes no entry for it)") {
		t.Errorf("CONNECT refusal = %q", b)
	}
}

func TestProxyDropsHopHeaders(t *testing.T) {
	pt := newProxyTest(t, ProxyRules{Allow: []string{"*"}})
	req, _ := http.NewRequest(http.MethodGet, "http://example.com/headers", nil)
	req.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	req.Header.Set("Connection", "X-Drop")
	req.Header.Set("X-Drop", "1")
	req.Header.Set("X-Keep", "1")
	resp, err := pt.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if got := string(b); got != `auth="" drop="" keep="1"` {
		t.Errorf("upstream saw %s", got)
	}
}

func TestProxyReloadsRules(t *testing.T) {
	pt := newProxyTest(t, ProxyRules{})
	c := pt.client()
	for i, step := range []struct {
		rules  *ProxyRules // nil removes the file
		status int
	}{
		{&ProxyRules{}, 403},
		{&ProxyRules{Allow: []string{"evil.test"}}, 200},
		{&ProxyRules{Allow: []string{"proxy.golang.org"}}, 403},
		{&ProxyRules{Allow: []string{"*"}}, 200},
		{nil, 403},
	} {
		if step.rules == nil {
			os.Remove(pt.rules)
		} else {
			pt.write(t, *step.rules)
		}
		if status, body := get(t, c, "http://evil.test/"); status != step.status {
			t.Errorf("step %d: GET = %d %q, want %d", i, status, body, step.status)
		}
	}
	// A file that does not read gives no rules.
	if err := os.WriteFile(pt.rules, []byte(`{"allow":"sideways"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	os.Chtimes(pt.rules, later, later)
	if status, _ := get(t, c, "http://evil.test/"); status != 403 {
		t.Errorf("bad rules: GET = %d, want 403", status)
	}
}

func TestProxyHealth(t *testing.T) {
	pt := newProxyTest(t, ProxyRules{})
	if err := CheckProxy(context.Background(), pt.url.Host); err != nil {
		t.Errorf("CheckProxy: %v", err)
	}
	status, _ := get(t, http.DefaultClient, pt.url.String()+"/other")
	if status != http.StatusBadRequest {
		t.Errorf("a request that is not a proxy's = %d", status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := CheckProxy(ctx, "127.0.0.1:1"); err == nil {
		t.Error("CheckProxy of nothing succeeded")
	}
}

// The production dialer refuses this machine and private networks on
// the address a name resolves to, before it connects: no rule opens
// them, however the destination is named.
func TestProxyRefusesLocalAddresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.json")
	if err := WriteProxyRules(path, ProxyRules{Allow: []string{"*"}}); err != nil {
		t.Fatal(err)
	}
	var logs []string
	p := NewProxy(path, func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) })
	srv := httptest.NewServer(p)
	defer srv.Close()
	pu, _ := url.Parse(srv.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 5 * time.Second}
	for _, u := range []string{"http://127.0.0.1/", "http://localhost/", "http://[::1]/", "http://169.254.169.254/latest/meta-data/", "http://10.0.0.1/"} {
		status, body := get(t, c, u)
		if status != 403 || !strings.Contains(body, "not a public address") {
			t.Errorf("GET %s = %d %q, want 403 naming a public address", u, status, body)
		}
	}
	conn, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT localhost:443 HTTP/1.1\r\nHost: localhost:443\r\n\r\n")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(b), "HTTP/1.1 403") {
		t.Errorf("CONNECT localhost:443 = %q", b)
	}
	if err := checkDial("8.8.8.8:443", nil); err != nil {
		t.Errorf("checkDial of a public address: %v", err)
	}
}

// A host with a zone is refused by name, under a domain and under *, on both a
// CONNECT and an absolute-URI request, and nothing is dialled: the zone names an
// interface of this machine, which no rule opens.
func TestProxyRefusesZonedHosts(t *testing.T) {
	const zoned = "2606:4700:4700::1111%25x.allowed.test"
	for _, tc := range []struct {
		name  string
		allow []string
	}{
		{"under a domain", []string{"*.allowed.test"}},
		{"under *", []string{"*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newProxyTest(t, ProxyRules{Allow: tc.allow})
			for _, req := range []string{
				"CONNECT [" + zoned + "]:443 HTTP/1.1\r\nHost: [" + zoned + "]:443\r\n\r\n",
				"GET http://[" + zoned + "]/ HTTP/1.1\r\nHost: [" + zoned + "]\r\nConnection: close\r\n\r\n",
			} {
				if got := rawExchange(t, pt.url.Host, req); !strings.HasPrefix(got, "HTTP/1.1 403") {
					t.Errorf("%q = %q, want 403", strings.SplitN(req, "\r\n", 2)[0], got)
				}
			}
			if len(pt.net.dialed) != 0 {
				t.Errorf("a zoned host was dialled: %q", pt.net.dialed)
			}
		})
	}
}

// rawExchange sends request to the proxy at addr over a connection of its own,
// and returns what the proxy writes back before it closes or the read ends.
func rawExchange(t *testing.T, addr, request string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, request)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(conn)
	return string(b)
}

// A Deny prefix refuses a dial the blocked rule lets through: the proxy's
// dialer Control checks the address dialled, so the cases run on the
// function itself and no network is needed.
func TestProxyDenyPrefixes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deny    []string
		address string
		want    error // nil for a dial that is allowed
	}{
		{"no deny: a public address is dialled", nil, "93.184.215.14:443", nil},
		{"the address itself", []string{"93.184.215.14/32"}, "93.184.215.14:443", errDenied},
		{"a prefix around it", []string{"93.184.0.0/16"}, "93.184.215.14:443", errDenied},
		{"other prefixes leave it", []string{"10.0.0.0/8", "93.184.216.0/24"}, "93.184.215.14:443", nil},
		{"the IPv4-mapped form is the same address", []string{"93.184.215.0/24"}, "[::ffff:93.184.215.14]:443", errDenied},
		{"an IPv6 prefix", []string{"2606:4700::/32"}, "[2606:4700:4700::1111]:443", errDenied},
		{"a public address with no deny", nil, "8.8.8.8:443", nil},
		{"a private address is blocked with no deny", nil, "10.0.0.1:443", errBlocked},
		{"a private address is blocked with a deny", []string{"93.184.215.0/24"}, "10.0.0.1:443", errBlocked},
		{"an address with a zone is blocked with no deny", nil, "[2606:4700:4700::1111%eth0]:443", errBlocked},
		{"an address with a zone is blocked whatever the deny", []string{"10.0.0.0/8"}, "[2606:4700:4700::1111%eth0]:443", errBlocked},
		{"a NAT64 address is blocked", nil, "[64:ff9b::808:808]:443", errBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "egress.json")
			rules := ProxyRules{Allow: []string{"*"}}
			for _, d := range tc.deny {
				rules.Deny = append(rules.Deny, netip.MustParsePrefix(d))
			}
			if err := WriteProxyRules(path, rules); err != nil {
				t.Fatal(err)
			}
			p := NewProxy(path, nil)
			err := p.control("tcp", tc.address, nil)
			if tc.want == nil {
				if err != nil {
					t.Errorf("control(%s) = %v, want a dial allowed", tc.address, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("control(%s) = %v, want %v", tc.address, err, tc.want)
			}
		})
	}
}

func TestHostAddresses(t *testing.T) {
	got, err := HostAddresses()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		if !p.IsValid() || p.Bits() != p.Addr().BitLen() || p.Addr().Is4In6() {
			t.Errorf("%v is not a single unmapped address", p)
		}
	}
}

func TestProxyRulesRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box", "egress.json")
	for _, tc := range []struct {
		name string
		r    ProxyRules
	}{
		{"hosts and prefixes", ProxyRules{
			Allow: []string{"proxy.golang.org", "*.example.com", "GitHub.com"},
			Deny:  []netip.Prefix{netip.MustParsePrefix("93.184.215.14/32"), netip.MustParsePrefix("2606:4700::/32")},
		}},
		{"star", ProxyRules{Allow: []string{"*"}}},
		{"nothing", ProxyRules{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := WriteProxyRules(path, tc.r); err != nil {
				t.Fatal(err)
			}
			got, err := ReadProxyRules(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Allow, tc.r.Allow) || !slices.Equal(got.Deny, tc.r.Deny) {
				t.Errorf("read back %+v, wrote %+v", got, tc.r)
			}
		})
	}
}

func TestWriteProxyRulesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    ProxyRules
	}{
		{"a wildcard over a bare label", ProxyRules{Allow: []string{"*.com"}}},
		{"a * in the middle", ProxyRules{Allow: []string{"a*b.example.com"}}},
		{"a scheme", ProxyRules{Allow: []string{"https://example.com"}}},
		{"an address", ProxyRules{Allow: []string{"93.184.215.14"}}},
		{"an invalid prefix", ProxyRules{Deny: []netip.Prefix{{}}}},
		{"an IPv4-mapped prefix", ProxyRules{Deny: []netip.Prefix{netip.MustParsePrefix("::ffff:10.0.0.0/104")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "egress.json")
			if err := WriteProxyRules(path, tc.r); err == nil {
				t.Error("WriteProxyRules accepted the rules")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("a refused write left a file: %v", err)
			}
		})
	}
}

func TestReadProxyRulesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"truncated", `{"allow":["evil.test"]`},
		{"a scheme", `{"allow":["https://x.example.com"]}`},
		{"a bare label", `{"allow":["*.example"]}`},
		{"an address", `{"allow":["10.0.0.1"]}`},
		{"a field it does not know", `{"alow":["x.example.com"]}`},
		{"a field of the old format", `{"internet":"on","allow":["x.example.com"]}`},
		{"data after the rules", `{"allow":[]} {"allow":[]}`},
		{"a prefix that is not one", `{"allow":["x.example.com"],"deny":["10.0.0.0/33"]}`},
		{"an IPv4-mapped prefix", `{"allow":[],"deny":["::ffff:10.0.0.0/104"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "egress.json")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadProxyRules(path)
			if err == nil {
				t.Errorf("ReadProxyRules(%s) = %+v, want an error", tc.content, got)
			}
			if len(got.Allow) != 0 || len(got.Deny) != 0 {
				t.Errorf("a refused file gave rules: %+v", got)
			}
		})
	}
	if _, err := ReadProxyRules(filepath.Join(t.TempDir(), "none.json")); err == nil {
		t.Error("a missing file read")
	}
}

func TestProxyMain(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			io.WriteString(w, "ok\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(healthy.Close)
	rules := filepath.Join(t.TempDir(), "egress.json")
	for _, tc := range []struct {
		name string
		args []string
		ok   bool
	}{
		{"--check of a proxy that answers", []string{"--check", strings.TrimPrefix(healthy.URL, "http://")}, true},
		{"--check of nothing", []string{"--check", "127.0.0.1:1"}, false},
		{"no --rules and no --check", []string{"--listen", "127.0.0.1:0"}, false},
		{"an argument that is not a flag", []string{"extra", "--rules", rules}, false},
		{"an unknown flag", []string{"--nope"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			err := ProxyMain(ctx, tc.args, io.Discard)
			if (err == nil) != tc.ok {
				t.Errorf("ProxyMain(%v) = %v, want ok %v", tc.args, err, tc.ok)
			}
		})
	}
}

// ProxyMain serves until its context ends, then returns nil.
func TestProxyMainServesUntilCancelled(t *testing.T) {
	rules := filepath.Join(t.TempDir(), "egress.json")
	if err := WriteProxyRules(rules, ProxyRules{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ProxyMain(ctx, []string{"--listen", "127.0.0.1:0", "--rules", rules}, io.Discard); err != nil {
		t.Errorf("ProxyMain after its context ended = %v, want nil", err)
	}
}
