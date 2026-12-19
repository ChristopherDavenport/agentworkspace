package agentworkspace

import (
	"fmt"
	"path"
	"strings"
)

// patternKind is how a RestorePattern matches.
type patternKind int

const (
	patternLiteral patternKind = iota // a/b/c: that path
	patternName                       // **/name: a file of that name at any depth
	patternGlob                       // **/*_test.go: a file whose name the glob matches, at any depth
	patternUnder                      // dir/**: every file under that directory
	patternAnyDir                     // **/testdata/**: every file under a directory of that name, at any depth
)

// RestorePattern is a parsed pattern of the grammar a plan's Restore and Remove lists,
// and a check's write guard, share. Every path it is matched against is relative to the
// location, slash-separated and clean. Make one with ParseRestore.
//
// The grammar has five forms, and nothing else:
//
//   - a literal path, a/b/c: that path;
//   - **/name: a file called name at any depth, the top of the location included;
//   - **/glob: a file whose base name matches the glob (path.Match: *, ? and [...])
//     at any depth, such as **/*_test.go or **/conftest.py. The glob is in the final
//     segment only;
//   - dir/**: every file under the directory dir (a path, with no glob character);
//   - **/dir/**: every file under a directory called dir (a name, with no glob
//     character and no /) at any depth, such as **/testdata/**. The directory
//     itself, as a file, is not matched, and mytestdata is not testdata.
//
// In a glob, a character class negates with ^ ([^a-z]), as path.Match has it; [! is
// refused, and so is a brace in any form ({go,py} is not supported: give two
// patterns). A glob character (* ? [ ]) anywhere else is refused, as are a path that is
// empty, absolute, holds a NUL, a backslash, an empty segment or a "." or ".." segment,
// one with a .git element, and the placeholder PlanOut. A .git path is never matched,
// whatever the pattern.
type RestorePattern struct {
	text string
	kind patternKind
	body string
}

// ParseRestore reads a pattern of the grammar above. An error names the fault; a glob
// that path.Match refuses wraps path.ErrBadPattern.
func ParseRestore(p string) (RestorePattern, error) {
	fail := func(format string, args ...any) (RestorePattern, error) {
		return RestorePattern{}, fmt.Errorf("agentworkspace: pattern %q "+format, append([]any{p}, args...)...)
	}
	switch {
	case p == "":
		return fail("is empty")
	case strings.Contains(p, PlanOut):
		return fail("holds %s, which is for commands and environment only", PlanOut)
	case strings.HasPrefix(p, "/"):
		return fail("is absolute")
	case strings.ContainsRune(p, 0) || strings.Contains(p, "\\"):
		return fail("holds a NUL or a backslash")
	}
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		switch seg {
		case "":
			return fail("has an empty segment")
		case ".", "..":
			return fail("has a %q segment, so it could leave the location", seg)
		case ".git":
			return fail("names a .git element")
		}
	}
	if strings.ContainsAny(p, "{}") {
		return fail("holds a brace: braces are not supported, give two patterns")
	}
	const glob = "*?[]"
	last := segs[len(segs)-1]
	rp := RestorePattern{text: p}
	switch {
	case len(segs) >= 3 && segs[0] == "**" && last == "**":
		// **/dir/**
		dir := strings.Join(segs[1:len(segs)-1], "/")
		if len(segs) != 3 || strings.ContainsAny(dir, glob) {
			return fail("wants **/ and one directory name with no glob character, then /**")
		}
		rp.kind, rp.body = patternAnyDir, dir
	case segs[0] == "**" && len(segs) == 2:
		// **/name or **/glob
		if strings.Contains(last, "[!") {
			return fail("holds [!: negation in a character class is [^...], as path.Match has it")
		}
		if strings.ContainsAny(last, "]") && !strings.ContainsAny(last, "[") {
			return fail("holds a glob character the grammar does not take")
		}
		if strings.ContainsAny(last, "*?[") {
			if _, err := path.Match(last, ""); err != nil {
				return RestorePattern{}, fmt.Errorf("agentworkspace: pattern %q: %w", p, err)
			}
			rp.kind, rp.body = patternGlob, last
		} else {
			if strings.ContainsAny(last, "]") {
				return fail("holds a glob character the grammar does not take")
			}
			rp.kind, rp.body = patternName, last
		}
	case last == "**" && len(segs) >= 2 && segs[0] != "**":
		// dir/**
		dir := strings.Join(segs[:len(segs)-1], "/")
		if strings.ContainsAny(dir, glob) {
			return fail("has a wildcard in its directory, where the grammar allows none")
		}
		rp.kind, rp.body = patternUnder, dir
	default:
		if strings.ContainsAny(p, glob) || segs[0] == "**" {
			return fail("has a wildcard where the grammar allows none: want a path, **/name, **/glob, dir/** or **/dir/**")
		}
		rp.kind, rp.body = patternLiteral, p
	}
	return rp, nil
}

// String is the pattern as it was written.
func (r RestorePattern) String() string { return r.text }

// Anchor is the path a pattern is rooted at, and true, for a pattern that names paths
// under one place in the location: the path itself for a literal, the directory for
// dir/**. A pattern that matches at any depth has none (false).
func (r RestorePattern) Anchor() (string, bool) {
	if r.kind == patternLiteral || r.kind == patternUnder {
		return r.body, true
	}
	return "", false
}

// Matches reports whether the pattern names the path p, which is relative to the
// location, slash-separated and clean. A path with a .git element matches nothing, and
// neither does one that is not local.
func (r RestorePattern) Matches(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return false
	}
	segs := strings.Split(p, "/")
	for _, seg := range segs {
		if seg == ".git" || seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	base := segs[len(segs)-1]
	switch r.kind {
	case patternName:
		return base == r.body
	case patternGlob:
		ok, err := path.Match(r.body, base)
		return err == nil && ok
	case patternUnder:
		return strings.HasPrefix(p, r.body+"/")
	case patternAnyDir:
		for _, seg := range segs[:len(segs)-1] {
			if seg == r.body {
				return true
			}
		}
		return false
	}
	return p == r.body
}
