package agentworkspace

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// MaxPlaceHosts is the most hosts a PlaceNetwork may name.
const MaxPlaceHosts = 256

// PlaceNetwork is the network a request asks a place to run on. Mode is
// NetworkNone (the string "none"), which has no route out, or NetworkAllow
// (the string "allow"), which reaches the Hosts through the maker's egress
// proxy and nothing else. Hosts are only for allow, and an allow network
// names at least one. Each host is what the proxy's allow list takes: a host
// name, *.domain for every name below domain, or * alone, each with an
// optional :port; a name with no port takes 80 and 443, and * names no port.
// The hosts are unique and at most MaxPlaceHosts.
type PlaceNetwork struct {
	// Mode is "none" or "allow".
	Mode string `json:"mode"`
	// Hosts are the hosts an allow network reaches.
	Hosts []string `json:"hosts,omitempty"`
}

// check reports every way n is not a network a place may run on, joined.
func (n PlaceNetwork) check() error {
	switch NetworkMode(n.Mode) {
	case NetworkNone:
		if len(n.Hosts) > 0 {
			return fmt.Errorf("agentworkspace: network none names hosts %q, which only mode allow may", n.Hosts)
		}
		return nil
	case NetworkAllow:
	default:
		return fmt.Errorf("agentworkspace: network mode %q is not none or allow", n.Mode)
	}
	var errs []error
	switch {
	case len(n.Hosts) == 0:
		errs = append(errs, errors.New("agentworkspace: network allow names no hosts"))
	case len(n.Hosts) > MaxPlaceHosts:
		errs = append(errs, fmt.Errorf("agentworkspace: network allow names %d hosts, over the %d a place may name", len(n.Hosts), MaxPlaceHosts))
	}
	seen := map[string]bool{}
	for _, h := range n.Hosts {
		if err := validPlaceHost(h); err != nil {
			errs = append(errs, fmt.Errorf("agentworkspace: network host %q: %w", h, err))
		}
		if seen[h] {
			errs = append(errs, fmt.Errorf("agentworkspace: network host %q is listed twice", h))
		}
		seen[h] = true
	}
	return errors.Join(errs...)
}

// validPlaceHost reports whether s is an allow entry the container package's
// proxy takes. It mirrors container's validHostPattern, which this root module
// cannot import; a test in checkout holds the two to each other.
func validPlaceHost(s string) error {
	name, port, hasPort := strings.Cut(s, ":")
	if hasPort {
		if name == "*" {
			return errors.New("* takes every name, so it names no port; list the names with their port")
		}
		if err := validPlacePort(port); err != nil {
			return err
		}
	}
	if name == "*" {
		return nil
	}
	name = strings.TrimPrefix(name, "*.")
	if name == "" {
		return errors.New("an empty host name")
	}
	for i := 0; i < len(name); i++ {
		if !isPlaceHostByte(name[i]) {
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

// isPlaceHostByte reports whether c may appear in a host name.
func isPlaceHostByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
}

// validPlacePort reports whether p is 1 to 65535 in decimal with no leading zero.
func validPlacePort(p string) error {
	v, err := strconv.ParseUint(p, 10, 16)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != p {
		return fmt.Errorf("port %q is not 1 to 65535 in decimal", p)
	}
	return nil
}
