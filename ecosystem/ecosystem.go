// Package ecosystem gives a language what it needs to be worked on in an
// isolated place: its toolchain, its caches, its dependencies and what the
// model should know, without opening the place to the network.
//
// An Ecosystem is a contract with one part for each thing a language needs
// from outside the place, and each part says where it runs:
//
//   - Recognise: is the project this language. Reads the project through an
//     *os.Root, so it cannot leave the project and never blocks on a FIFO.
//   - Toolchain: the version wanted, the pins that ask for it, and the command
//     that checks the place has it. The check runs inside, offline.
//   - Caches: directories the place needs. The host copy of a shared cache is
//     never written by a place; inside it is read-only, or an overlay where the
//     language writes into it. A place's own cache is writable and kept to that
//     place. The maker resolves where a cache lives on the host with
//     ResolveCacheDir and puts it in the place, except a cache mounted under a
//     home directory (Cache.Under).
//   - Offline: the variables that keep the toolchain from reaching out. They
//     are set inside.
//   - Dependencies: a fetch.Request that adds or resolves packages. It runs
//     outside, through package fetch and its Runner, under policy.
//   - AfterFetch: the commands that take the fetched files in, run inside,
//     offline.
//   - Context: notes for the model.
//   - Dirs: the directory names the language's tools fill, which a fetch does
//     not walk as the project's own.
//
// Two homes are in play, and each use of {home} says which. The place's home
// directory is the maker's to give, so an implementation names none. An offline
// variable's value may start with the placeholder {home}, which stands for the
// place's home; the maker expands it with ExpandHome before it sets the
// variable. A cache's Dir is a host location, an absolute path on the machine
// the maker runs on, so it never holds {home}: the host's home is not the
// place's.
//
// The insulation rule holds in every implementation. A language reaches the
// outside only through its implementation of this contract: anything that
// needs the network runs outside, through fetch, and reaches only the hosts
// the implementation names. What comes back enters the place as files
// (manifests, lockfiles and caches), never as network. Registry credentials
// go to the fetch side only; the place never holds them, so an Offline
// variable or an AfterFetch command never carries one. Anything that runs
// inside runs with the Offline variables. The host copy of a shared cache is
// never written by a place, so a place cannot poison the host's cache for the
// next place.
//
// The package imports fetch and never the reverse, and nothing here opens a
// place or names a kind of place. The plan a part returns is data a maker
// applies: a dax box turns the caches into mounts and the variables into its
// environment; local work uses it only to state what it found. Member turns an
// ecosystem into the place statement's member (package agentworkspace's
// Ecosystem), and imports the root package, which imports nothing of this one.
//
// Resolving a cache's host directory. A literal Dir is cleaned. A command Dir
// is run by the maker, never by a language, under ResolveCacheDir's rules: in a
// fresh empty temporary directory, with a minimal environment (HOME and PATH from
// the maker, the variables the cache's DirEnv sets, and of the maker's own only
// the cache's Env, those its DirPass names and the XDG cache and data homes) and
// a PATH without the project's own directory, killed at a timeout, and it must
// print one absolute line. The result is refused when it is a credential or a
// whole home, whatever the command says it is, and no implementation can switch
// that off. A command's output is checked, not trusted, and it runs on the
// host, so it is the only host code a cache entry runs.
//
// The package is the contract alone: it holds no language. The languages, their
// config and the conformance table every Ecosystem holds to are in the module
// github.com/ChristopherDavenport/agentecosystem.
package ecosystem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// Ecosystem is one language's part in the contract. An implementation returns
// copies: a caller may change what a method returns without changing the
// implementation.
type Ecosystem interface {
	// Name is the language's name.
	Name() string
	// Recognise reports whether the project under root is this language's, from
	// its files, which it reads through root alone.
	Recognise(root *os.Root) bool
	// Toolchain is the version the language wants, its pins and the command
	// that prints the version the place has.
	Toolchain() Toolchain
	// Caches are the directories the language needs in the place.
	Caches() []Cache
	// Offline are the variables, NAME to value, that keep the toolchain offline
	// inside the place. They hold no credential. A value may start with {home},
	// the place's home directory; the maker expands it with ExpandHome.
	Offline() map[string]string
	// Dependencies is the fetch request that adds the packages named in add to
	// the project's directory dir, relative to the project's root ("." for the
	// root), or that resolves them when add is empty. It fails when the language
	// cannot fetch, or when no command runs with add.
	Dependencies(dir string, add []string) (fetch.Request, error)
	// AfterFetch are the commands that take the brought-back files in, run inside
	// the place in order, offline. They hold no credential and no placeholder.
	AfterFetch() [][]string
	// Context are notes for the model about how the language is worked on here.
	Context() []string
	// Dirs are the directory names the language's tools fill, which a fetch does
	// not walk as the project's own.
	Dirs() Dirs
}

// Dirs are directory names the language's tools fill. Each is one path element,
// such as a name, never a path, and is matched at any depth of the project. A
// maker joins the names of all its ecosystems, not only of the one that fetches,
// since a project holds what each of them filled. They are what fetch.Options
// takes as Never and OnlyTracked, so a name in both is never entered.
type Dirs struct {
	// Never are the names a fetch's walk never enters. .git is never entered
	// anyway, so it need not be named.
	Never []string `json:"never,omitempty"`
	// OnlyTracked are the names the walk enters only when HEAD tracks a file
	// under them, since a project may keep its own files under such a name.
	OnlyTracked []string `json:"only_tracked,omitempty"`
}

// Access is how a place may use a cache.
type Access int

const (
	// Shared is a cache the host keeps for every place. The host copy is never
	// written by a place: inside, the place sees it read-only, or as an overlay
	// when Cache.Overlay says the language writes into it.
	Shared Access = iota + 1
	// PerPlace is a cache kept to one place. It is writable inside.
	PerPlace
)

// String is the access's name in config: "shared" or "place".
func (a Access) String() string {
	switch a {
	case Shared:
		return "shared"
	case PerPlace:
		return "place"
	}
	return fmt.Sprintf("Access(%d)", int(a))
}

// Cache is one directory a language needs in the place.
type Cache struct {
	// Name keys the cache within its language. The fetch fills it under the
	// staging directory's subdirectory of the same name.
	Name string `json:"name"`
	// Env, when given, is the variable set in the place to the cache's path. With
	// Under, it names the variable that holds the place's home directory the cache
	// is mounted under, which the language's Offline variables must set to an
	// absolute, clean path, or to one that starts with the place's {home}.
	Env string `json:"env,omitempty"`
	// Access is Shared or PerPlace.
	Access Access `json:"access"`
	// Dir is where the cache lives on the host: a literal path, which is absolute
	// and clean, or a command that prints one. Neither holds {home}, since that
	// names the place's home and the host's cache is not in it. The maker resolves
	// it.
	Dir CacheDir `json:"dir"`
	// DirEnv are variables set for a command Dir, such as those that keep the
	// program it runs offline. They are set on the host, for that command alone,
	// and win over a passed variable of the same name. Each name is a variable
	// name other than HOME and PATH, which are the maker's, and no value holds a
	// NUL. On a literal Dir, ResolveCacheDir refuses them.
	DirEnv map[string]string `json:"dir_env,omitempty"`
	// DirPass names the host's variables a command Dir may see, beside Env and
	// the XDG cache and data homes: ResolveCacheDir takes their values from
	// ResolveOptions.Environ. Each name is a variable name other than HOME and
	// PATH. On a literal Dir, ResolveCacheDir refuses them. The refusals keep the
	// maker's own values and are no boundary: a command Dir runs on the host and
	// is trusted as the maker's config is, so what it may see is for the
	// implementation to keep free of credentials.
	DirPass []string `json:"dir_pass,omitempty"`
	// Under, when given, mounts the cache inside the place at Under below the home
	// directory Env names, so the cache is one directory under the home and not
	// the home itself. Relative, clean, with no .. element, and not ".".
	Under string `json:"under,omitempty"`
	// Overlay, on a shared cache, says the language writes into it inside the
	// place: the place sees an overlay on the host copy, so the writes stay in the
	// place. Only a shared cache may be an overlay.
	Overlay bool `json:"overlay,omitempty"`
	// Replace lists paths within the cache that an ingest overwrites rather than
	// keeps: the brought-back cache replaces the old one there instead of
	// merging, which an index needs. Each is a relative pattern with no .. element.
	// fetch.Request has no field for it; the maker applies it when the cache is
	// ingested into the place, not at the bring-back.
	Replace []string `json:"replace,omitempty"`
	// ReadRoot makes the cache a read root of the place's tools: read, grep and
	// glob may follow a dependency into it, and never write it. Only a shared
	// cache may be one. The root is the cache's place in the place, the path
	// Member states for it, never Dir: what a place brings in is in its own layer,
	// not in the host's copy. Member does not state read roots, and nothing in this
	// package consumes ReadRoot yet; a maker that makes one reads it from here.
	ReadRoot bool `json:"read_root,omitempty"`
}

// CacheDir is where a cache lives on the host: a literal path, or a command that
// prints one. In JSON a string is Path, and an array of strings is Command.
type CacheDir struct {
	Path    string
	Command []string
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

// Toolchain is a language's toolchain: the command that prints the version the
// place has, and the pins that ask for a version.
type Toolchain struct {
	// Version is the command whose output names the toolchain's version, run
	// inside the place, offline.
	Version []string
	// Pins are the files in the project that ask for a version.
	Pins []Pin
}

// Pin is a file in the project that asks for a toolchain version.
type Pin struct {
	// File is the file's path, relative to the project's root.
	File string `json:"file"`
	// Match is an RE2 expression whose first group is the version asked for.
	Match string `json:"match"`
	// Version, when given, is the command whose output the version is compared
	// with, in place of the toolchain's version command.
	Version []string `json:"version,omitempty"`
}

// pinFileLimit bounds how much of a pin's file is read: a pin is near the top of
// its file.
const pinFileLimit = 64 << 10

// Want returns the version a pin asks for under root: its first group. ok is
// false when the file is absent or does not match, which is no request, not an
// error. The file is read through root, confined to it, and only if it is a
// regular file: a link, a FIFO or a device is an error, never opened.
func (p Pin) Want(root *os.Root) (version string, ok bool, err error) {
	b, ok, err := readProject(root, p.File, pinFileLimit)
	if err != nil || !ok {
		return "", false, err
	}
	re, err := regexp.Compile(p.Match)
	if err != nil {
		return "", false, fmt.Errorf("%s: its match does not compile: %w", p.File, err)
	}
	m := re.FindSubmatch(b)
	if len(m) < 2 || m[1] == nil {
		return "", false, nil
	}
	return string(m[1]), true, nil
}

// readProject reads at most limit bytes of the regular file rel under root. ok is
// false when rel is absent. The file is checked with Lstat before it is opened,
// so a FIFO or a device is refused without being opened; the open is
// non-blocking, and the opened file must be the one Lstat saw.
func readProject(root *os.Root, rel string, limit int64) (b []byte, ok bool, err error) {
	before, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", rel, err)
	}
	if !before.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s: want a regular file, not a link, a FIFO or a device", rel)
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", rel, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(fi, before) {
		return nil, false, fmt.Errorf("%s: want the regular file that was checked, not a link, a FIFO or a file that changed", rel)
	}
	b, err = io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", rel, err)
	}
	return b, true, nil
}

// homePlaceholder stands for the place's home directory, at the start of an
// offline variable's value or of a value a cache's Under home is read from. A
// host path never holds it.
const homePlaceholder = "{home}"

// ExpandHome returns value with its leading {home} replaced by home, the place's
// home directory the maker gives. It expands an offline variable's value only,
// never a host path, which holds no {home}. A value with no {home} is returned
// as it is. {home} is replaced only at the start of value and only when the value
// is {home} alone or {home} followed by /; anywhere else, and more than once, it
// is an error. home must be absolute; an empty or relative home is an error,
// whatever value is.
func ExpandHome(value, home string) (string, error) {
	if home == "" || !path.IsAbs(home) {
		return "", fmt.Errorf("home %q: want an absolute path", home)
	}
	if strings.Count(value, homePlaceholder) == 0 {
		return value, nil
	}
	if !leadingHome(value) || strings.Count(value, homePlaceholder) > 1 {
		return "", fmt.Errorf("%q: %s is only the leading element, followed by / or the end", value, homePlaceholder)
	}
	h := path.Clean(home)
	rest := value[len(homePlaceholder):]
	if rest == "" {
		return h, nil
	}
	return strings.TrimSuffix(h, "/") + rest, nil
}

// leadingHome reports whether p is {home} alone or {home} followed by /, the
// only form in which the placeholder may stand in a value.
func leadingHome(p string) bool {
	return p == homePlaceholder || strings.HasPrefix(p, homePlaceholder+"/")
}
