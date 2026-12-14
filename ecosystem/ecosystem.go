// Package ecosystem gives a language what it needs to be worked on in an
// isolated place: its toolchain, its caches, its dependencies and what the
// model should know, without opening the place to the network.
//
// An Ecosystem is a contract with one part for each thing a language needs
// from outside the place, and each part says where it runs:
//
//   - Recognise: is the project this language. Reads the project through an
//     fs.FS.
//   - Toolchain: the version wanted, the pins that ask for it, and the command
//     that checks the place has it. The check runs inside, offline.
//   - Caches: directories the place needs. A shared cache is read-only inside;
//     a place's own cache is writable and kept to that place. The maker
//     resolves where a cache lives on the host and puts it in the place.
//   - Offline: the variables that keep the toolchain from reaching out. They
//     are set inside.
//   - Dependencies: a fetch.Request that adds or resolves packages. It runs
//     outside, through package fetch and its Runner, under policy.
//   - AfterFetch: the commands that take the fetched files in, run inside,
//     offline.
//   - Context: notes for the model.
//
// The insulation rule holds in every implementation. A language reaches the
// outside only through its implementation of this contract: anything that
// needs the network runs outside, through fetch, and reaches only the hosts
// the implementation names. What comes back enters the place as files
// (manifests, lockfiles and caches), never as network. Registry credentials
// go to the fetch side only; the place never holds them, so an Offline
// variable or an AfterFetch command never carries one. Anything that runs
// inside runs with the Offline variables. A shared cache is read-only inside,
// so a place cannot poison the host's cache for the next place.
//
// The package imports fetch and never the reverse, and nothing here opens a
// place or names a kind of place. The plan a part returns is data a maker
// applies: a dax box turns the caches into mounts and the variables into its
// environment; local work uses it only to state what it found.
//
// FromConfig is the generic implementation, from JSON. Detect and Shipped
// give the shipped languages, which are config, not code.
package ecosystem

import (
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// Ecosystem is one language's part in the contract. An implementation returns
// copies: a caller may change what a method returns without changing the
// implementation.
type Ecosystem interface {
	// Name is the language's name, such as "go" or "npm".
	Name() string
	// Recognise reports whether the project in fsys is this language's, from
	// its files.
	Recognise(fsys fs.FS) bool
	// Toolchain is the version the language wants, its pins and the command
	// that prints the version the place has.
	Toolchain() Toolchain
	// Caches are the directories the language needs in the place.
	Caches() []Cache
	// Offline are the variables, NAME to value, that keep the toolchain offline
	// inside the place. They hold no credential.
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
}

// Access is how a place may use a cache.
type Access int

const (
	// Shared is a cache the host keeps for every place. It is read-only inside,
	// so nothing a place does reaches it.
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
	// Env, when given, is the variable set in the place to the cache's path.
	Env string `json:"env,omitempty"`
	// Access is Shared or PerPlace.
	Access Access `json:"access"`
	// Dir is where the cache lives on the host, a literal path or a command
	// that prints one. The maker resolves it.
	Dir CacheDir `json:"dir"`
}

// CacheDir is where a cache lives on the host: a literal path, or a command that
// prints one. In JSON a string is Path, and an array of strings is Command.
type CacheDir struct {
	Path    string
	Command []string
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

// Want returns the version a pin asks for in fsys: its first group. ok is false
// when the file is absent or does not match, which is no request, not an error.
func (p Pin) Want(fsys fs.FS) (version string, ok bool, err error) {
	f, err := fsys.Open(p.File)
	if err != nil {
		return "", false, nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, pinFileLimit))
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", p.File, err)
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

// credentialName reports whether a variable name holds a credential: a token,
// a password, a secret, an auth setting or a key. A variable the place holds
// must not be one.
func credentialName(name string) bool {
	n := strings.ToLower(name)
	for _, word := range []string{"token", "password", "passwd", "secret", "credential", "auth", "apikey", "api_key", "netrc", "username"} {
		if strings.Contains(n, word) {
			return true
		}
	}
	return false
}
