package fetch

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	cacheName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// stagingToken is the placeholder in a variable's value for the staging
// directory.
const stagingToken = "{staging}"

// Check reports whether r is a request the engine can run. It checks the
// request's shape: a command with a program, a host that is a DNS name with an
// optional port, a variable name, a directory, patterns and caches that are
// relative and have no .. element, and the one placeholder. It does not check
// what the hosts may be; Prepare's Options do that.
func (r Request) Check() error {
	if len(r.Commands) == 0 {
		return errors.New("commands: want at least one command")
	}
	for i, cmd := range r.Commands {
		if len(cmd) == 0 || cmd[0] == "" {
			return fmt.Errorf("command %d: want a program as its first element", i+1)
		}
	}
	if len(r.Hosts) == 0 {
		return errors.New("hosts: want at least one host")
	}
	for _, h := range r.Hosts {
		if err := checkHost(h); err != nil {
			return err
		}
	}
	for _, k := range sortedKeys(r.Env) {
		if !envName.MatchString(k) {
			return fmt.Errorf("env %q: want a variable name", k)
		}
		if strings.ContainsAny(strings.ReplaceAll(r.Env[k], stagingToken, ""), "{}") {
			return fmt.Errorf("env %q value %q: the only placeholder is %s", k, r.Env[k], stagingToken)
		}
	}
	if d := dirOf(r.Dir); d != "." && !plainPath(d) {
		return fmt.Errorf("dir %q: want a relative path with no .. element", r.Dir)
	}
	if len(r.Start) == 0 {
		return errors.New("start: want at least one file")
	}
	for _, p := range r.Start {
		if err := checkPattern("start", p); err != nil {
			return err
		}
	}
	for _, p := range r.Stubs {
		if err := checkStub(p); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, c := range r.Caches {
		if !cacheName.MatchString(c) {
			return fmt.Errorf("cache %q: want lower-case letters, digits and inner hyphens, starting with a letter", c)
		}
		if seen[c] {
			return fmt.Errorf("cache %q: named twice", c)
		}
		seen[c] = true
	}
	for _, p := range r.Back.Whole {
		if err := checkPattern("back whole", p); err != nil {
			return err
		}
	}
	for _, p := range sortedKeys(r.Back.JSONFields) {
		if err := checkPattern("back json_fields", p); err != nil {
			return err
		}
		for _, m := range r.Back.JSONFields[p] {
			if m == "" {
				return fmt.Errorf("back json_fields %q: want a non-empty member name", p)
			}
		}
	}
	for _, p := range r.Refuse.Exists {
		if err := checkPattern("refuse exists", p); err != nil {
			return err
		}
	}
	for _, p := range sortedKeys(r.Refuse.Contains) {
		if err := checkPattern("refuse contains", p); err != nil {
			return err
		}
		for _, s := range r.Refuse.Contains[p] {
			if s == "" {
				return fmt.Errorf("refuse contains %q: want a non-empty string", p)
			}
		}
	}
	return nil
}

// checkHost refuses a host that is not a DNS name with an optional port: a
// wildcard, an IP address, a malformed label, or a port out of 1 to 65535.
func checkHost(h string) error {
	name := h
	if strings.Contains(h, ":") {
		n, p, err := net.SplitHostPort(h)
		if err != nil {
			return fmt.Errorf("hosts %q: want a DNS name with an optional :port: %v", h, err)
		}
		if v, err := strconv.ParseUint(p, 10, 16); err != nil || v == 0 {
			return fmt.Errorf("hosts %q: the port is 1 to 65535", h)
		}
		name = n
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return fmt.Errorf("hosts %q: want a DNS name with at least one dot", h)
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return fmt.Errorf("hosts %q: want labels of lower-case letters, digits and inner hyphens, no wildcard", h)
		}
	}
	if net.ParseIP(name) != nil {
		return fmt.Errorf("hosts %q: want a DNS name, not an IP address", h)
	}
	return nil
}

// checkPattern refuses a pattern that is neither a relative path with no wildcard
// nor **/ and a file name.
func checkPattern(field, p string) error {
	if name, ok := strings.CutPrefix(p, "**/"); ok {
		if !literalName(name) {
			return fmt.Errorf("%s %q: want **/ and a file name with no wildcard and no /", field, p)
		}
		return nil
	}
	if !plainPath(p) || strings.ContainsAny(p, "*?[\\") {
		return fmt.Errorf("%s %q: want a relative path with no wildcard and no .. element, or **/ and a file name", field, p)
	}
	return nil
}

// checkStub refuses a stub pattern that is not **/ and a glob. The glob may hold
// *, but not ?, [, \ or /, and needs a character that is not *.
func checkStub(p string) error {
	glob, ok := strings.CutPrefix(p, "**/")
	if !ok || strings.ContainsAny(glob, `?[\/`) || strings.Trim(glob, "*") == "" {
		return fmt.Errorf("stubs %q: want **/ and a glob that may hold * but not ?, [, \\ or /, and a character that is not *", p)
	}
	return nil
}

// matchPath reports whether the pattern names rel, a slash-separated path
// relative to the project's root. A relative path names that file alone; **/
// and a name matches a file of that name at any depth.
func matchPath(pattern, rel string) bool {
	if name, ok := strings.CutPrefix(pattern, "**/"); ok {
		return path.Base(rel) == name
	}
	return rel == pattern
}

// matchAny reports whether one of the patterns names rel.
func matchAny(patterns []string, rel string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return matchPath(p, rel) })
}

// matchStub reports whether the stub pattern **/glob matches rel: the last
// element of rel matches the glob. A pattern without **/ matches nothing.
func matchStub(pattern, rel string) bool {
	glob, ok := strings.CutPrefix(pattern, "**/")
	if !ok {
		return false
	}
	m, err := path.Match(glob, path.Base(rel))
	return err == nil && m
}

// literalName is a file name a pattern may name: non-empty, with no separator or
// wildcard, and not . or ..
func literalName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/*?[\`)
}

// plainPath is a relative, clean slash path with no .. element.
func plainPath(p string) bool {
	return p != "" && p != "." && !path.IsAbs(p) && path.Clean(p) == p && !slices.Contains(strings.Split(p, "/"), "..")
}

// sortedKeys is a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
