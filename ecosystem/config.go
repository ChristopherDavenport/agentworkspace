package ecosystem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// Config is one language's entry as JSON, the generic implementation's input.
// Parsing is strict: an unknown field is an error, so a recipe with an ingest
// command, which the fetch never supports, is refused rather than ignored.
type Config struct {
	// Detect are file names whose presence at a project's root makes the
	// language apply there.
	Detect []string `json:"detect"`
	// Caches are the directories the place needs.
	Caches []Cache `json:"caches"`
	// Env are the offline variables set inside the place. They hold no
	// credential. A value may start with {home}, the place's home directory, which
	// the maker gives and expands with ExpandHome; {home} is only the leading
	// element of a value, and a host path never holds it.
	Env map[string]string `json:"env,omitempty"`
	// Version is the command that prints the toolchain's version, run inside.
	Version []string `json:"version"`
	// Pins are the files that ask for a toolchain version.
	Pins []Pin `json:"pins,omitempty"`
	// Fetch is the language's fetch section; nil when it cannot fetch.
	Fetch *FetchConfig `json:"fetch,omitempty"`
	// AfterFetch are the commands that take the fetched files in, run inside
	// the place, offline. They hold no placeholder.
	AfterFetch [][]string `json:"after_fetch,omitempty"`
	// Notes are what the model should know about the language here.
	Notes []string `json:"notes,omitempty"`
}

// FetchConfig is a language's fetch section: the hosts a fetch may reach, the
// manifests it is given, the commands that fetch, and what comes back.
type FetchConfig struct {
	// Hosts are the DNS names, each with an optional port, that the fetch may
	// reach.
	Hosts []string `json:"hosts"`
	// Manifests are the project files the fetch starts from: a relative path,
	// or **/ and a file name.
	Manifests []string `json:"manifests"`
	// Stubs are **/ and a glob whose matching files are made empty.
	Stubs []string `json:"stubs,omitempty"`
	// Env are the variables for the commands. {staging} stands for the staging
	// directory.
	Env map[string]string `json:"env,omitempty"`
	// Run are the commands, in order. A step is one command, or alternatives of
	// which the first whose placeholders are satisfied runs.
	Run []Step `json:"run"`
	// Back names what comes back into the project.
	Back BackConfig `json:"back"`
	// Refuse names the files and contents that refuse a fetch.
	Refuse RefuseConfig `json:"refuse,omitzero"`
}

// BackConfig is the Back section as JSON.
type BackConfig struct {
	Whole      []string            `json:"whole,omitempty"`
	JSONFields map[string][]string `json:"json_fields,omitempty"`
}

// RefuseConfig is the Refuse section as JSON.
type RefuseConfig struct {
	Exists   []string            `json:"exists,omitempty"`
	Contains map[string][]string `json:"contains,omitempty"`
}

// Step is one command of a fetch, or alternatives of which the first whose
// placeholders are satisfied runs. In JSON a step is an array of strings (one
// command) or an array of such arrays (alternatives).
type Step struct {
	Alternatives [][]string
}

// The placeholders of a run command: {add} needs at least one add entry, and
// {add?} expands to nothing when there is none. Each is a whole element, right
// after "--".
const (
	placeholderAdd      = "{add}"
	placeholderAddMaybe = "{add?}"
)

// MarshalJSON writes one command as a flat array of strings, and alternatives as
// an array of such arrays.
func (s Step) MarshalJSON() ([]byte, error) {
	if len(s.Alternatives) == 1 {
		return json.Marshal(s.Alternatives[0])
	}
	return json.Marshal(s.Alternatives)
}

// UnmarshalJSON reads an array of strings as one command and an array of arrays
// of strings as alternatives. Any other value is an error.
func (s *Step) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '[' {
		return fmt.Errorf("a step: want a command (an array of strings) or alternatives (an array of such arrays), not %s", b)
	}
	var cmd []string
	if err := json.Unmarshal(b, &cmd); err == nil {
		s.Alternatives = [][]string{cmd}
		return nil
	}
	var alts [][]string
	if err := json.Unmarshal(b, &alts); err != nil {
		return fmt.Errorf("a step: want a command (an array of strings) or alternatives (an array of such arrays), not %s", b)
	}
	s.Alternatives = alts
	return nil
}

// choose returns the first alternative whose placeholders are satisfied,
// expanded with add. With none satisfied it returns false: the step is skipped.
func (s Step) choose(add []string) ([]string, bool) {
	for _, alt := range s.Alternatives {
		if cmd, ok := expand(alt, add); ok {
			return cmd, true
		}
	}
	return nil, false
}

// expand is one command with its placeholder filled from add. A command with no
// placeholder is copied. ok is false when it holds {add} and add is empty.
func expand(cmd []string, add []string) ([]string, bool) {
	i := slices.IndexFunc(cmd, func(el string) bool {
		return el == placeholderAdd || el == placeholderAddMaybe
	})
	if i < 0 {
		return slices.Clone(cmd), true
	}
	if cmd[i] == placeholderAdd && len(add) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(cmd)-1+len(add))
	out = append(out, cmd[:i]...)
	out = append(out, add...)
	out = append(out, cmd[i+1:]...)
	return out, true
}

// ParseConfig reads a set of language entries, keyed by name, from JSON. Unknown
// fields are an error at every level. The entries are not checked; FromConfig
// checks each.
func ParseConfig(data []byte) (map[string]Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var out map[string]Config
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("ecosystems: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("ecosystems: want one JSON object and nothing after it")
	}
	return out, nil
}

// FromConfig is the generic implementation of Ecosystem: the language named name,
// from its config. It checks the config and refuses one the contract does not
// allow: a name that is not a name, a cache with no access or two directories,
// a variable the place would hold that is a credential or a URL with user
// information, an after-fetch command with a placeholder, and a fetch section
// package fetch would refuse. The error names the field and the value at fault.
func FromConfig(name string, c Config) (Ecosystem, error) {
	if err := checkConfig(name, c); err != nil {
		return nil, err
	}
	return &generic{name: name, c: c}, nil
}

// generic is a language built from its config.
type generic struct {
	name string
	c    Config
}

// Name is the language's name.
func (g *generic) Name() string { return g.name }

// Recognise reports whether one of the language's detect names is a regular file
// at the project's root under root. A link, a FIFO or a device of that name does
// not count, and none is opened.
func (g *generic) Recognise(root *os.Root) bool {
	for _, d := range g.c.Detect {
		if fi, err := root.Lstat(d); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// Toolchain is the version command and the pins.
func (g *generic) Toolchain() Toolchain {
	t := Toolchain{Version: slices.Clone(g.c.Version)}
	for _, p := range g.c.Pins {
		p.Version = slices.Clone(p.Version)
		t.Pins = append(t.Pins, p)
	}
	return t
}

// Caches are the language's caches, as copies.
func (g *generic) Caches() []Cache {
	out := make([]Cache, 0, len(g.c.Caches))
	for _, c := range g.c.Caches {
		c.Dir.Command = slices.Clone(c.Dir.Command)
		out = append(out, c)
	}
	return out
}

// Offline is the language's offline variables.
func (g *generic) Offline() map[string]string {
	return maps.Clone(g.c.Env)
}

// Dependencies is the fetch request that adds the packages in add, or resolves
// them when add is empty: the steps that run with add, in order, the fetch's
// hosts, its manifests and back section, and the names of its caches. The fetch
// runs no command that a step does not name.
func (g *generic) Dependencies(dir string, add []string) (fetch.Request, error) {
	if g.c.Fetch == nil {
		return fetch.Request{}, fmt.Errorf("ecosystem %q cannot fetch: it has no fetch section", g.name)
	}
	if dir != "." && !plainPath(dir) {
		return fetch.Request{}, fmt.Errorf("ecosystem %q: dir %q: want a relative path with no .. element", g.name, dir)
	}
	f := g.c.Fetch
	var cmds [][]string
	for _, s := range f.Run {
		if cmd, ok := s.choose(add); ok {
			cmds = append(cmds, cmd)
		}
	}
	if len(cmds) == 0 {
		return fetch.Request{}, fmt.Errorf("ecosystem %q: no command of its fetch runs with add %q", g.name, add)
	}
	var caches []string
	for _, c := range g.c.Caches {
		caches = append(caches, c.Name)
	}
	return fetch.Request{
		Commands: cmds,
		Env:      maps.Clone(f.Env),
		Hosts:    slices.Clone(f.Hosts),
		Start:    slices.Clone(f.Manifests),
		Stubs:    slices.Clone(f.Stubs),
		Dir:      dir,
		Caches:   caches,
		Back: fetch.Back{
			Whole:      slices.Clone(f.Back.Whole),
			JSONFields: cloneMap(f.Back.JSONFields),
		},
		Refuse: fetch.Refusal{
			Exists:   slices.Clone(f.Refuse.Exists),
			Contains: cloneMap(f.Refuse.Contains),
		},
	}, nil
}

// AfterFetch are the commands that run inside after a fetch, as copies.
func (g *generic) AfterFetch() [][]string {
	out := make([][]string, 0, len(g.c.AfterFetch))
	for _, cmd := range g.c.AfterFetch {
		out = append(out, slices.Clone(cmd))
	}
	return out
}

// Context are the language's notes, as a copy.
func (g *generic) Context() []string {
	return slices.Clone(g.c.Notes)
}

// cloneMap copies a map of slices, one level down.
func cloneMap(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// MarshalJSON writes an access as its config name.
func (a Access) MarshalJSON() ([]byte, error) {
	if a != Shared && a != PerPlace {
		return nil, fmt.Errorf("access: %s is not shared or place", a)
	}
	return json.Marshal(a.String())
}

// UnmarshalJSON reads an access from "shared" or "place".
func (a *Access) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("access: want a string, shared or place: %w", err)
	}
	switch s {
	case "shared":
		*a = Shared
	case "place":
		*a = PerPlace
	default:
		return fmt.Errorf("access %q: want shared or place", s)
	}
	return nil
}

// MarshalJSON writes Command as an array when it is set, else Path as a string.
func (d CacheDir) MarshalJSON() ([]byte, error) {
	if d.Command != nil {
		return json.Marshal(d.Command)
	}
	return json.Marshal(d.Path)
}

// UnmarshalJSON reads a string as Path and an array of strings as Command. Any
// other value is an error.
func (d *CacheDir) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) > 0 && b[0] == '"':
		var p string
		if err := json.Unmarshal(b, &p); err != nil {
			return err
		}
		*d = CacheDir{Path: p}
	case len(b) > 0 && b[0] == '[':
		var c []string
		if err := json.Unmarshal(b, &c); err != nil {
			return err
		}
		*d = CacheDir{Command: c}
	default:
		return fmt.Errorf("dir: want a path (a JSON string) or a command (an array of strings), not %s", b)
	}
	return nil
}

var (
	ecosystemName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	envName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// checkConfig refuses a config the contract does not allow. Its errors name the
// field.
func checkConfig(name string, c Config) error {
	field := fmt.Sprintf("ecosystem %q", name)
	if !ecosystemName.MatchString(name) {
		return fmt.Errorf("ecosystem %q: want lower-case letters, digits and inner hyphens, starting with a letter", name)
	}
	if len(c.Detect) == 0 {
		return fmt.Errorf("%s detect: want at least one file name", field)
	}
	for _, d := range c.Detect {
		if !plainPath(d) {
			return fmt.Errorf("%s detect %q: want a plain relative name", field, d)
		}
	}
	if err := checkArgv(field+" version", c.Version); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, cache := range c.Caches {
		if err := checkCache(field, cache); err != nil {
			return err
		}
		if seen[cache.Name] {
			return fmt.Errorf("%s cache %q: the name is used twice", field, cache.Name)
		}
		seen[cache.Name] = true
	}
	for _, k := range sortedKeys(c.Env) {
		if !envName.MatchString(k) {
			return fmt.Errorf("%s env %q: want a variable name", field, k)
		}
		if credentialName(k) {
			return fmt.Errorf("%s env %q: a credential is not set in the place; registry credentials stay on the fetch side", field, k)
		}
		if v := c.Env[k]; strings.Contains(v, "://") && strings.Contains(v, "@") {
			return fmt.Errorf("%s env %q: a URL with user information is a credential; it is not set in the place", field, k)
		}
		if err := checkHome(fmt.Sprintf("%s env %q", field, k), c.Env[k]); err != nil {
			return err
		}
	}
	mounted := map[string]string{}
	for _, cache := range c.Caches {
		if cache.Under == "" {
			continue
		}
		home, ok := c.Env[cache.Env]
		if !ok {
			return fmt.Errorf("%s cache %q: under %q: the offline variable %q, the home it is mounted under, is not set", field, cache.Name, cache.Under, cache.Env)
		}
		if !homeAbsolute(home) || path.Clean(home) != home {
			return fmt.Errorf("%s cache %q: under %q: the place's home %s=%q is not an absolute, clean path or one starting with {home}", field, cache.Name, cache.Under, cache.Env, home)
		}
		where := path.Join(home, cache.Under)
		if other, dup := mounted[where]; dup {
			return fmt.Errorf("%s cache %q: %q is also the cache %q", field, cache.Name, where, other)
		}
		mounted[where] = cache.Name
	}
	for _, p := range c.Pins {
		if !plainPath(p.File) {
			return fmt.Errorf("%s pin %q: want a plain relative file name", field, p.File)
		}
		re, err := regexp.Compile(p.Match)
		if err != nil {
			return fmt.Errorf("%s pin %q match: %w", field, p.File, err)
		}
		if re.NumSubexp() < 1 {
			return fmt.Errorf("%s pin %q match %q: want a group for the version", field, p.File, p.Match)
		}
		if p.Version != nil {
			if err := checkArgv(fmt.Sprintf("%s pin %q version", field, p.File), p.Version); err != nil {
				return err
			}
		}
	}
	for _, cmd := range c.AfterFetch {
		if err := checkAfterFetch(field, cmd); err != nil {
			return err
		}
	}
	if c.Fetch != nil {
		var caches []string
		for _, cache := range c.Caches {
			caches = append(caches, cache.Name)
		}
		if err := checkFetch(field, *c.Fetch, caches); err != nil {
			return err
		}
	}
	return nil
}

// checkCache refuses a cache whose name, access, directory or variable is not one
// the place can use.
func checkCache(entry string, c Cache) error {
	field := fmt.Sprintf("%s cache %q", entry, c.Name)
	if !ecosystemName.MatchString(c.Name) {
		return fmt.Errorf("%s: want lower-case letters, digits and inner hyphens, starting with a letter", field)
	}
	if c.Access != Shared && c.Access != PerPlace {
		return fmt.Errorf("%s access: want shared or place", field)
	}
	switch {
	case c.Dir.Path != "" && c.Dir.Command != nil:
		return fmt.Errorf("%s dir: give a path or a command, not both", field)
	case c.Dir.Path == "" && c.Dir.Command == nil:
		return fmt.Errorf("%s dir: give a path or a command", field)
	case c.Dir.Command != nil:
		if err := checkArgv(field+" dir", c.Dir.Command); err != nil {
			return err
		}
		for _, el := range c.Dir.Command {
			if strings.Contains(el, homePlaceholder) {
				return fmt.Errorf("%s dir %q: %s is the place's home, which a command on the host does not have; the host's directory is what the command prints", field, c.Dir.Command, homePlaceholder)
			}
		}
	case strings.Contains(c.Dir.Path, homePlaceholder):
		return fmt.Errorf("%s dir %q: %s is the place's home, which a cache's host directory does not have; give the host's path", field, c.Dir.Path, homePlaceholder)
	case !path.IsAbs(c.Dir.Path) || path.Clean(c.Dir.Path) != c.Dir.Path:
		return fmt.Errorf("%s dir %q: want an absolute, clean host path", field, c.Dir.Path)
	case credentialDir(c.Dir.Path):
		return fmt.Errorf("%s dir %q: it is a credential or a whole home directory, which a place never mounts; mount the one cache under it with under", field, c.Dir.Path)
	}
	if c.Env != "" && !envName.MatchString(c.Env) {
		return fmt.Errorf("%s env %q: want a variable name", field, c.Env)
	}
	if c.Under != "" {
		if c.Env == "" {
			return fmt.Errorf("%s under %q: give env, the variable that names the home it is mounted under", field, c.Under)
		}
		if !plainPath(c.Under) {
			return fmt.Errorf("%s under %q: want a relative, clean path other than . with no .. element", field, c.Under)
		}
	}
	if c.Overlay && c.Access != Shared {
		return fmt.Errorf("%s overlay: only a shared cache is an overlay", field)
	}
	if c.ReadRoot && c.Access != Shared {
		return fmt.Errorf("%s read_root: only a shared cache is a read root", field)
	}
	for _, r := range c.Replace {
		if !relativePattern(r) {
			return fmt.Errorf("%s replace %q: want a relative pattern with no .. element", field, r)
		}
	}
	return nil
}

// credentialHomes are the names a literal cache directory must not have: a
// credential file, a credential directory, or a whole tool home that holds them
// (the cargo home is ~/.cargo, which holds credentials.toml). A cache is one
// directory under such a home, mounted with Under.
var credentialHomes = []string{"credentials.toml", "credentials", ".ssh", ".gnupg", ".docker", ".aws", ".npmrc", ".cargo"}

// credentialDir reports whether a literal host directory is a credential, or a
// whole home directory a place never mounts: one of credentialHomes by its last
// element; the root, /home, /root, /Users; or a path exactly one element under
// /home or /Users, which is a user's home. A command's directory is checked when
// the maker resolves it, since its output is not known here.
func credentialDir(p string) bool {
	if slices.Contains(credentialHomes, path.Base(p)) {
		return true
	}
	switch p {
	case "/", "/home", "/root", "/Users":
		return true
	}
	for _, parent := range []string{"/home/", "/Users/"} {
		if rest, ok := strings.CutPrefix(p, parent); ok && rest != "" && !strings.Contains(rest, "/") {
			return true
		}
	}
	return false
}

// checkHome refuses a value in which {home} stands anywhere but at its start, or
// more than once: the placeholder is only the leading element, followed by /
// or the end. An empty value and a value with no placeholder are fine. field
// names the value in the error.
func checkHome(field, v string) error {
	if !strings.Contains(v, homePlaceholder) {
		return nil
	}
	if !leadingHome(v) || strings.Count(v, homePlaceholder) > 1 {
		return fmt.Errorf("%s %q: %s is only the leading element, followed by / or the end", field, v, homePlaceholder)
	}
	return nil
}

// homeAbsolute reports whether home, the place's home an Under cache is mounted
// below, is an absolute path, or one that starts with {home}, the place's home the
// maker gives and ExpandHome expands. Whether home is clean is the caller's check.
func homeAbsolute(p string) bool {
	return path.IsAbs(p) || leadingHome(p)
}

// relativePattern is a relative pattern with no .. element.
func relativePattern(p string) bool {
	return p != "" && !path.IsAbs(p) && !slices.Contains(strings.Split(p, "/"), "..")
}

// checkFetch refuses a fetch section the fetch cannot run: each run command
// checked for its placeholders, then the whole request checked by package fetch
// with a sample add.
func checkFetch(entry string, f FetchConfig, caches []string) error {
	field := entry + " fetch"
	if len(f.Run) == 0 {
		return fmt.Errorf("%s run: want at least one step", field)
	}
	var sample [][]string
	for i, s := range f.Run {
		if len(s.Alternatives) == 0 {
			return fmt.Errorf("%s run step %d: want a command or alternatives", field, i+1)
		}
		for _, alt := range s.Alternatives {
			if err := checkRunCommand(alt); err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
			cmd, _ := expand(alt, []string{"x"})
			sample = append(sample, cmd)
		}
	}
	req := fetch.Request{
		Commands: sample,
		Env:      f.Env,
		Hosts:    f.Hosts,
		Start:    f.Manifests,
		Stubs:    f.Stubs,
		Caches:   caches,
		Back:     fetch.Back{Whole: f.Back.Whole, JSONFields: f.Back.JSONFields},
		Refuse:   fetch.Refusal{Exists: f.Refuse.Exists, Contains: f.Refuse.Contains},
	}
	if err := req.Check(); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// checkRunCommand refuses a run command with no program, a program that is not a
// literal, a brace that is not one of the two placeholders, more than one
// placeholder, or a placeholder not right after --.
func checkRunCommand(cmd []string) error {
	switch {
	case len(cmd) == 0:
		return errors.New("run: an empty command")
	case cmd[0] == "" || strings.ContainsAny(cmd[0], "{}"):
		return fmt.Errorf("run %q: the first element is the program, a literal", cmd)
	}
	places := 0
	for _, el := range cmd {
		if el == placeholderAdd || el == placeholderAddMaybe {
			places++
		}
	}
	if places > 1 {
		return fmt.Errorf("run %q: at most one of {add} and {add?} in a command", cmd)
	}
	for i, el := range cmd {
		switch {
		case el == placeholderAdd || el == placeholderAddMaybe:
			if i == 0 || cmd[i-1] != "--" {
				return fmt.Errorf("run %q: %s must come right after --", cmd, el)
			}
		case strings.ContainsAny(el, "{}"):
			return fmt.Errorf("run %q: %q is not a placeholder; the only ones are {add} and {add?}, each a whole element", cmd, el)
		}
	}
	return nil
}

// checkAfterFetch refuses an after-fetch command with no program, a placeholder,
// or a credential assigned as a variable.
func checkAfterFetch(entry string, cmd []string) error {
	if err := checkArgv(entry+" after_fetch", cmd); err != nil {
		return err
	}
	for _, el := range cmd {
		if strings.ContainsAny(el, "{}") {
			return fmt.Errorf("%s after_fetch %q: no placeholders in a command that runs in the place", entry, cmd)
		}
		if k, _, ok := strings.Cut(el, "="); ok && credentialName(k) {
			return fmt.Errorf("%s after_fetch %q: a credential is not set in the place", entry, cmd)
		}
	}
	return nil
}

// checkArgv refuses a command with no program.
func checkArgv(field string, argv []string) error {
	if len(argv) == 0 || argv[0] == "" {
		return fmt.Errorf("%s: want a command whose first element is the program", field)
	}
	return nil
}

// plainPath is a relative, clean slash path with no .. element.
func plainPath(p string) bool {
	return p != "" && p != "." && !path.IsAbs(p) && path.Clean(p) == p && !slices.Contains(strings.Split(p, "/"), "..")
}

// sortedKeys is a map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
