package agentworkspace

import (
	"errors"
	"path"
	"strings"
	"testing"
)

func TestParseRestoreRefusals(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", "empty"},
		{"/abs", "absolute"},
		{"a/../b", ".."},
		{"./a", `"." segment`},
		{"a//b", "empty segment"},
		{`a\b`, "backslash"},
		{"a\x00b", "NUL"},
		{".git/config", ".git"},
		{"a/.git/hooks/x", ".git"},
		{"**/.git", ".git"},
		{"**/.git/**", ".git"},
		{"a/{out}", "{out}"},
		{"a/*.go", "wildcard"},
		{"*.go", "wildcard"},
		{"a/*/b", "wildcard"},
		{"**", "wildcard"},
		{"**/", "empty"},
		{"**/a/b", "wildcard"},
		{"**/a/b/**", "one directory name"},
		{"**/*/**", "one directory name"},
		{"**/te?t/**", "one directory name"},
		{"a/*/**", "wildcard"},
		{"**/{a,b}", "braces are not supported"},
		{"**/*.{go,py}", "give two patterns"},
		{"dir/{a,b}/**", "braces"},
		{"a/{b}", "braces"},
		{"**/{a}/**", "braces"},
		{"**/[!a]*", "[^"},
		{"**/x[!0-9].go", "negation"},
		{"**/a]", "glob character"},
		{"**/**/x", "wildcard"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			if _, err := ParseRestore(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ParseRestore(%q) err = %v, want one naming %q", tc.in, err, tc.want)
			}
		})
	}
	if _, err := ParseRestore("**/[a"); !errors.Is(err, path.ErrBadPattern) {
		t.Errorf("a malformed glob: err = %v, want path.ErrBadPattern", err)
	}
}

func TestRestorePatternMatches(t *testing.T) {
	tests := []struct {
		pattern string
		yes, no []string
	}{
		{"a/b.go", []string{"a/b.go"}, []string{"a/b.go.bak", "x/a/b.go", "a", "a/b.go/c"}},
		{"**/go.mod", []string{"go.mod", "svc/go.mod", "a/b/go.mod"}, []string{"go.mod/x", "xgo.mod", "go.mod.bak"}},
		{"dir/**", []string{"dir/f", "dir/s/f"}, []string{"dir", "dirx/f", "x/dir/f"}},
		{"**/*_test.go", []string{"a_test.go", "x/y/a_test.go", "pkg/z_test.go"}, []string{"a_test.go.bak", "a_test.gox", "test.go", "x/a_test.go/b"}},
		{"**/conftest.py", []string{"conftest.py", "t/conftest.py"}, []string{"conftest.pyc", "t/conftest.py/x"}},
		{"**/te?t_[ab].py", []string{"test_a.py", "x/text_b.py"}, []string{"test_c.py", "test_ab.py"}},
		{"**/testdata/**", []string{"testdata/f", "p/testdata/d/f", "a/b/testdata/x.json"}, []string{"p/testdata", "testdata", "p/mytestdata/f", "p/testdata2/f", "p/testdata.go"}},
		{"**/[^a]*.go", []string{"b.go", "x/c.go"}, []string{"a.go", "x/a.go"}},
		{"**/*_test.go", nil, []string{".git/a_test.go", "x/.git/a_test.go"}},
		{"**/testdata/**", nil, []string{".git/testdata/f", "testdata/.git/f"}},
		{"dir/**", nil, []string{"dir/.git/f"}},
	}
	for _, tc := range tests {
		t.Run(tc.pattern, func(t *testing.T) {
			rp, err := ParseRestore(tc.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if rp.String() != tc.pattern {
				t.Errorf("String = %q", rp.String())
			}
			for _, p := range tc.yes {
				if !rp.Matches(p) {
					t.Errorf("%s does not match %s", tc.pattern, p)
				}
			}
			for _, p := range tc.no {
				if rp.Matches(p) {
					t.Errorf("%s matches %s", tc.pattern, p)
				}
			}
		})
	}
	for _, p := range []string{"", "/a", "a/", "a//b", "../a", "a/../b", "./a"} {
		for _, pat := range []string{"**/*.go", "**/a", "d/**", "a", "**/d/**"} {
			rp, _ := ParseRestore(pat)
			if rp.Matches(p) {
				t.Errorf("%s matches the unclean path %q", pat, p)
			}
		}
	}
}

func TestRestorePatternAnchor(t *testing.T) {
	for pat, want := range map[string]string{"a/b": "a/b", "d/**": "d"} {
		rp, _ := ParseRestore(pat)
		if got, ok := rp.Anchor(); !ok || got != want {
			t.Errorf("Anchor(%s) = %q, %t", pat, got, ok)
		}
	}
	for _, pat := range []string{"**/x", "**/*_test.go", "**/d/**"} {
		rp, _ := ParseRestore(pat)
		if _, ok := rp.Anchor(); ok {
			t.Errorf("%s has an anchor", pat)
		}
	}
}

func TestPlanCheckTakesTheNewForms(t *testing.T) {
	p := Plan{Run: []PlanCommand{{Argv: []string{"a"}}}, Restore: []string{"**/*_test.go", "**/testdata/**"}, Remove: []string{"**/conftest.py"}}
	if err := p.Check(); err != nil {
		t.Fatal(err)
	}
	p.Restore = []string{"a/*.go", "**/[x"}
	err := p.Check()
	if err == nil || !strings.Contains(err.Error(), "wildcard") || !errors.Is(err, path.ErrBadPattern) {
		t.Errorf("err = %v, want both faults", err)
	}
}
