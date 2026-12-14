package ecosystem

import (
	_ "embed"
	"fmt"
	"os"
	"slices"
	"sync"
)

// shippedJSON is the shipped languages: Go, npm, pnpm, cargo and uv, as config.
//
//go:embed ecosystems.json
var shippedJSON []byte

// Shipped returns the shipped entries, parsed, keyed by name. A program that adds
// or replaces an entry starts from this, and then calls FromConfig on each.
func Shipped() (map[string]Config, error) {
	return ParseConfig(shippedJSON)
}

// defaults are the shipped languages, built once.
var defaults = sync.OnceValues(func() ([]Ecosystem, error) {
	entries, err := Shipped()
	if err != nil {
		return nil, err
	}
	var out []Ecosystem
	for _, name := range sortedKeys(entries) {
		e, err := FromConfig(name, entries[name])
		if err != nil {
			return nil, fmt.Errorf("shipped ecosystem: %w", err)
		}
		out = append(out, e)
	}
	return out, nil
})

// Defaults returns the shipped languages, in name order. The error is the one a
// broken shipped entry gives, which a test keeps from happening.
func Defaults() ([]Ecosystem, error) {
	ds, err := defaults()
	if err != nil {
		return nil, err
	}
	return slices.Clone(ds), nil
}

// Detect returns the shipped languages that the project under root is, in name
// order: each whose detect file is a regular file at the project's root. It
// panics if a shipped entry is invalid; Defaults returns that error, and a test
// keeps the shipped entries valid.
func Detect(root *os.Root) []Ecosystem {
	ds, err := defaults()
	if err != nil {
		panic(err)
	}
	var out []Ecosystem
	for _, e := range ds {
		if e.Recognise(root) {
			out = append(out, e)
		}
	}
	return out
}
