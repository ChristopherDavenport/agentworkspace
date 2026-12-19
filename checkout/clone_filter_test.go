package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// filterDrivers writes the person's global git configuration (under the HOME
// isolatedGit set) with three filter drivers, each a script that appends a
// line to its own marker file: fsmudge has a smudge program, fclean a clean
// program, and fproc a long-running process program. None is required. It
// returns the three marker files' paths, in that order.
func filterDrivers(t *testing.T) (smudge, clean, process string) {
	t.Helper()
	dir := t.TempDir()
	script := func(name string) (script, marker string) {
		marker = filepath.Join(dir, name+".marker")
		script = filepath.Join(dir, name+".sh")
		body := "#!/bin/sh\necho " + name + " >> " + marker + "\ncat\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return script, marker
	}
	s, smudge := script("smudge")
	c, clean := script("clean")
	p, process := script("process")
	cfg := fmt.Sprintf("[filter \"fsmudge\"]\n\tsmudge = %s\n[filter \"fclean\"]\n\tclean = %s\n[filter \"fproc\"]\n\tprocess = %s\n", s, c, p)
	home := os.Getenv("HOME")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return smudge, clean, process
}

// filterFiles commits, in repo's current branch, a .gitattributes that gives
// each of three files one of the drivers, and the files. The drivers must not
// be configured yet, so this commit runs none of them.
func filterFiles(t *testing.T, g *Git, repo string) {
	t.Helper()
	writeFile(t, filepath.Join(repo, ".gitattributes"), "a.smudge filter=fsmudge\nb.clean filter=fclean\nc.proc filter=fproc\n")
	writeFile(t, filepath.Join(repo, "a.smudge"), "a\n")
	writeFile(t, filepath.Join(repo, "b.clean"), "b\n")
	writeFile(t, filepath.Join(repo, "c.proc"), "c\n")
	gitRun(t, g, repo, "add", "-A")
	gitRun(t, g, repo, "commit", "--quiet", "-m", "filters")
}

func markers(t *testing.T, files ...string) (ran []string) {
	t.Helper()
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			ran = append(ran, filepath.Base(f))
		}
	}
	return ran
}

// TestAResumeRunsNoFilterDriverOfThePerson is a resume branch whose tip an
// agent wrote, with a .gitattributes naming the person's global filter
// drivers. Cloning from it must run none of them on the host.
func TestAResumeRunsNoFilterDriverOfThePerson(t *testing.T) {
	g := isolatedGit(t)
	person := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, person)
	gitRun(t, g, person, "checkout", "--quiet", "-b", "workspace/x/main")
	filterFiles(t, g, person)
	gitRun(t, g, person, "checkout", "--quiet", "main")
	smudge, clean, process := filterDrivers(t)

	rc, err := Clone(context.Background(), g, landID, person, filepath.Join(t.TempDir(), "app"), &ObjectSlots{}, "workspace/x/main")
	if err != nil {
		t.Fatal(err)
	}
	if ran := markers(t, smudge, clean, process); len(ran) > 0 {
		t.Errorf("the person's filter drivers ran on a resumed tip: %v", ran)
	}
	// The tree is the stored content, unfiltered.
	for _, f := range []string{"a.smudge", "b.clean", "c.proc"} {
		if _, err := os.Stat(filepath.Join(rc.Clone, f)); err != nil {
			t.Errorf("the resumed tree lacks %s: %v", f, err)
		}
	}
}

// TestACloneOfThePersonsOwnTreeRunsTheirFilters is the control: the person's
// own committed files and their own filters, with no resume. The smudge driver
// runs, as the person meant it to, so the test above would catch one running.
func TestACloneOfThePersonsOwnTreeRunsTheirFilters(t *testing.T) {
	g := isolatedGit(t)
	person := filepath.Join(t.TempDir(), "app")
	newRepo(t, g, person)
	filterFiles(t, g, person)
	smudge, _, _ := filterDrivers(t)

	if _, err := Clone(context.Background(), g, landID, person, filepath.Join(t.TempDir(), "app"), &ObjectSlots{}, ""); err != nil {
		t.Fatal(err)
	}
	if ran := markers(t, smudge); len(ran) == 0 {
		t.Error("the person's smudge driver did not run on their own tree")
	}
}

// nestedResumeFixture is a folder ws with a repository a that holds a nested
// repository at a/inner, and a branch of a, workspace/x/main, whose tip tracks
// inner as a gitlink and adds the filter files. The person's filter drivers are
// defined after that commit, so only a later git call can run them.
func nestedResumeFixture(t *testing.T) (*dockerFixture, [3]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	f := newDockerFixtureOver(t, "a")
	a := filepath.Join(f.ws, "a")
	inner := filepath.Join(a, "inner")
	newRepo(t, f.g, inner)
	innerHead := gitRun(t, f.g, inner, "rev-parse", "HEAD")
	gitRun(t, f.g, a, "checkout", "--quiet", "-b", "workspace/x/main")
	gitRun(t, f.g, a, "update-index", "--add", "--cacheinfo", "160000,"+innerHead+",inner")
	filterFiles(t, f.g, a)
	gitRun(t, f.g, a, "checkout", "--quiet", "main")
	smudge, clean, process := filterDrivers(t)
	return f, [3]string{smudge, clean, process}
}

// TestAResumeWithANestedCloneRunsNoFilterDriver is a resumed repository that
// holds a nested clone, so Make recomputes its start tree after the clones are
// made. That add -A over the agent's tree must run none of the person's drivers.
func TestAResumeWithANestedCloneRunsNoFilterDriver(t *testing.T) {
	f, m := nestedResumeFixture(t)
	req := makeRequest(f.ws)
	req.From = []agentworkspace.ResumeFrom{{Path: "a", Branch: "workspace/x/main"}}
	if _, err := f.m.Make(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if ran := markers(t, m[:]...); len(ran) > 0 {
		t.Errorf("the person's filter drivers ran over a resumed tree: %v", ran)
	}
}

// TestRWMakeAndReturnRunNoFilterDriverOverTheAgentsWrites is an rw place over a
// repository whose files carry the person's filter drivers. Make reads the
// person's own tree before the place exists, so a driver may run then. Once the
// place has started and the agent has written a file, the return's host git
// calls (a mixed reset and a cached diff, neither of which reads work tree
// content) run none.
func TestRWMakeAndReturnRunNoFilterDriverOverTheAgentsWrites(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	var m []string
	p := newRWPlacedScripts(t, func(app string) {
		g := testGit(t)
		writeFile(t, filepath.Join(app, ".gitattributes"), "a.smudge filter=fsmudge\nb.clean filter=fclean\nc.proc filter=fproc\n")
		for _, f := range []string{"a.smudge", "b.clean", "c.proc"} {
			writeFile(t, filepath.Join(app, f), f+"\n")
		}
		gitRun(t, g, app, "add", "-A", ".gitattributes", "a.smudge", "b.clean", "c.proc")
		gitRun(t, g, app, "commit", "--quiet", "-m", "filters")
		s, c, pr := filterDrivers(t)
		m = []string{s, c, pr}
	})
	for _, f := range m {
		os.Remove(f) // what Make ran over the person's own tree does not count
	}
	for _, f := range []string{"a.smudge", "b.clean", "c.proc"} {
		writeFile(t, filepath.Join(p.app, f), "agent wrote "+f+"\n")
	}
	p.release(t)
	if _, err := p.m.Return(ctx, p.id); err != nil {
		t.Fatalf("Return: %v", err)
	}
	if ran := markers(t, m...); len(ran) > 0 {
		t.Errorf("host git ran the person's filter drivers over the agent's writes: %v", ran)
	}
}
