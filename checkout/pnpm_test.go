package checkout

import "testing"

// TestPnpmMetadataIsReplaced holds the shipped pnpm metadata cache's replace
// patterns to the names pnpm gives: its metadata files, which change when a
// package gets a new version, are taken from the fetch, and everything else it
// keeps in its cache directory is left as the place has it.
func TestPnpmMetadataIsReplaced(t *testing.T) {
	patterns := cacheReplace(shippedEcosystem(t, "pnpm", nil), "metadata")
	for rel, want := range map[string]bool{
		"metadata/registry.npmjs.org/vitest.json":                  true, // pnpm 8 and 9
		"metadata-v1.2/registry.npmjs.org/vitest.json":             true,
		"metadata-v1.3/registry.npmjs.org/vitest.json":             true, // pnpm 9 and 10
		"metadata-v1.3/registry.npmjs.org/@vitest/expect.json":     true,
		"metadata-full-v1.3/registry.npmjs.org/vitest.json":        true,
		"metadata-ff-v1.3/registry.npmjs.org/vitest.json":          true,
		"v11/metadata/https%3A+registry.npmjs.org/vitest.jsonl":    true,
		"v12/metadata/https%3A+registry.npmjs.org/vitest.jsonl":    true, // pnpm 11 and 12
		"v12/metadata-full/registry.npmjs.org/vitest.jsonl":        true,
		"v12/metadata-full-filtered/registry.npmjs.org/a.jsonl":    true,
		"lockfile-verified.jsonl":                                  false,
		"dlx/0123abcd/pkg/node_modules/metadata-v1.3/package.json": false,
		"v12/other/a.json": false,
	} {
		if got := matchAnyIngest(patterns, rel); got != want {
			t.Errorf("%q: replaced %v, want %v (patterns %v)", rel, got, want, patterns)
		}
	}
}
