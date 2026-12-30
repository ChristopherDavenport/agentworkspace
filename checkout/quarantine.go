package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// intake is one bundle a place packed, to be taken into a kept repository that
// only the host writes. The design is docs/derive.md, "The snapshot" and "The
// derived place".
type intake struct {
	// Bundle is the host path of the bundle.
	Bundle string
	// Scratch is an existing directory the intake makes its scratch repository
	// in, and removes again.
	Scratch string
	// Dest is the kept bare repository. It is made when it does not exist, with
	// an empty template and DestAlternates; one that exists keeps its alternates.
	Dest string
	// DestAlternates are the object directories Dest borrows from, written when
	// Dest is made.
	DestAlternates []string
	// ScratchAlternates are the object directories the scratch repository
	// borrows from, which the bundle's prerequisites must be found in. They may
	// name more than DestAlternates: what the scratch repository borrows and Dest
	// does not is copied into Dest by the fetch.
	ScratchAlternates []string
	// RefPrefix is where each head is held in Dest: RefPrefix plus the head's
	// name as a return names it. It starts with "refs/" and ends with "/".
	RefPrefix string
	// Starts are the commits the bundle's work starts from. When given, the
	// commits past them are read for a gitlink added where a start had none,
	// which refuses the bundle, as a return does, and a bundle whose work names
	// an object that neither it nor the starts' history holds is refused
	// (holdsItsWork). Without them those checks do not run: the first would have
	// to walk the whole history. An oid that is no commit
	// in the scratch repository is left out.
	Starts []string
}

// takenHead is one head of a bundle after intake: the ref it is held under in
// Dest and the commit it names.
type takenHead struct {
	Ref string // in Dest: RefPrefix plus the head's name
	OID string
	// Bundle is the ref the bundle named it by.
	Bundle string
}

// takeBundle takes the bundle in in into in.Dest, with its objects checked, and
// returns the heads it holds. It lists and names the heads as a return does
// (listHeads: a branch or a detached head, a name outside the charset
// sanitised, any other ref left out), unbundles into a scratch repository,
// checks the work for a new gitlink, and fetches from the scratch repository
// into Dest with fetch.fsckObjects and transfer.fsckObjects on, so the objects
// are checked as they cross and no history is walked. The scratch repository is
// removed on every path out.
//
// Every alternate is a host-only path: absolute, clean, and not inside any
// directory in forbidden, which the caller fills with the place's clone
// directories (and anything else a place can write). A path that is refused
// refuses the intake before anything is made.
func takeBundle(ctx context.Context, g *Git, in intake, forbidden []string) (heads []takenHead, err error) {
	if err := checkIntake(ctx, g, in, forbidden); err != nil {
		return nil, err
	}
	l := &lander{ctx: ctx, g: g, req: LandRequest{Bundle: in.Bundle, Scratch: in.Scratch}}
	listed, err := l.listHeads()
	if err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return nil, refusef("the bundle holds no branch or detached head")
	}

	q, err := os.MkdirTemp(in.Scratch, "intake-*.git")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(q)) }()
	if _, err := g.Run(ctx, in.Scratch, "init", "--bare", "--quiet", "--template=", q); err != nil {
		return nil, err
	}
	if err := writeAltFile(filepath.Join(q, "objects", "info", "alternates"), in.ScratchAlternates); err != nil {
		return nil, err
	}
	if _, err := g.Run(ctx, q, "bundle", "unbundle", in.Bundle); err != nil {
		return nil, fault(ctx, err, "the bundle does not unbundle")
	}
	for _, h := range listed {
		if _, err := g.Run(ctx, q, "update-ref", "refs/land/"+h.key, h.oid); err != nil {
			return nil, bundleFault(ctx, err, "the bundle's "+h.ref+" is not an object it holds")
		}
	}
	if len(in.Starts) > 0 {
		starts, err := l.peelStarts(q, in.Starts)
		if err != nil {
			return nil, err
		}
		changes, err := l.rangeChanges(q, listed, starts)
		if err != nil {
			return nil, err
		}
		if err := l.checkGitlinks(q, changes, starts); err != nil {
			return nil, err
		}
		if err := l.holdsItsWork(q, listed, starts); err != nil {
			return nil, err
		}
	}

	_, statErr := os.Lstat(in.Dest)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		if err := makeKept(ctx, g, in); err != nil {
			return nil, err
		}
		// A repository this call made does not outlive its failure.
		defer func() {
			if err != nil {
				err = errors.Join(err, os.RemoveAll(in.Dest))
			}
		}()
	case statErr != nil:
		return nil, statErr
	}
	args := []string{
		"-c", "fetch.fsckObjects=true",
		"-c", "transfer.fsckObjects=true",
		// No detached maintenance: it would write into a repository the
		// maker may remove next.
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"fetch", "--quiet", "--no-tags", "--recurse-submodules=no", "--no-write-fetch-head",
		q, "+refs/land/*:" + in.RefPrefix + "*",
	}
	if _, err := g.Run(ctx, in.Dest, args...); err != nil {
		return nil, fault(ctx, err, "the bundle's objects did not pass the fetch's checks")
	}
	for _, h := range listed {
		ref := in.RefPrefix + h.key
		out, err := g.Run(ctx, in.Dest, "rev-parse", "--verify", "--quiet", ref)
		if err != nil || strings.TrimSpace(string(out)) != h.oid {
			return nil, refusef("the fetch did not bring %s at %s", h.ref, h.oid)
		}
		heads = append(heads, takenHead{Ref: ref, OID: h.oid, Bundle: h.ref})
	}
	return heads, nil
}

// holdsItsWork refuses a bundle whose work names an object that neither the bundle nor
// the history of starts holds, such as a parent the place knows only by its id. The
// scratch repository q would find it in the person's repository, which it borrows, and
// what is made of the work next, for a place, would show it. So the bundle is taken
// once more into a repository that has the starts' history alone.
func (l *lander) holdsItsWork(q string, heads []landHead, starts []string) (err error) {
	own, err := os.MkdirTemp(l.req.Scratch, "own-*.git")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(own)) }()
	if _, err := l.g.Run(l.ctx, l.req.Scratch, "init", "--bare", "--quiet", "--template=", own); err != nil {
		return err
	}
	if err := ownObjects(l.ctx, l.g, q, own, starts); err != nil {
		return err
	}
	const what = "the work names an object that the place does not hold"
	if _, err := l.g.Run(l.ctx, own, "bundle", "unbundle", l.req.Bundle); err != nil {
		return bundleFault(l.ctx, err, what)
	}
	args := []string{"rev-list", "--objects", "--quiet"}
	for _, h := range heads {
		args = append(args, h.oid)
	}
	if _, err := l.g.Run(l.ctx, own, append(append(args, "--not"), starts...)...); err != nil {
		return bundleFault(l.ctx, err, what)
	}
	return nil
}

// makeKept makes the kept repository in.Dest: bare, with an empty template, and
// with DestAlternates. A failure removes what was made.
func makeKept(ctx context.Context, g *Git, in intake) (err error) {
	if err := os.MkdirAll(filepath.Dir(in.Dest), 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(in.Dest))
		}
	}()
	if _, err := g.Run(ctx, filepath.Dir(in.Dest), "init", "--bare", "--quiet", "--template=", in.Dest); err != nil {
		return err
	}
	return writeAltFile(filepath.Join(in.Dest, "objects", "info", "alternates"), in.DestAlternates)
}

// writeAlternates writes one object directory for each line to file. It writes
// nothing for none.
func writeAltFile(file string, dirs []string) error {
	if len(dirs) == 0 {
		return nil
	}
	return os.WriteFile(file, []byte(strings.Join(dirs, "\n")+"\n"), 0o600)
}

// checkIntake refuses an intake whose paths are not what the rules need: the
// bundle, scratch directory and destination named and absolute, a ref prefix
// git takes, and every alternate a host-only path.
func checkIntake(ctx context.Context, g *Git, in intake, forbidden []string) error {
	for name, p := range map[string]string{"bundle": in.Bundle, "scratch directory": in.Scratch, "destination": in.Dest} {
		if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("checkout: intake: the %s %q is not an absolute, clean path", name, p)
		}
	}
	if fi, err := os.Stat(in.Scratch); err != nil || !fi.IsDir() {
		return fmt.Errorf("checkout: intake: scratch %s is not a directory", in.Scratch)
	}
	if !strings.HasPrefix(in.RefPrefix, "refs/") || !strings.HasSuffix(in.RefPrefix, "/") {
		return fmt.Errorf("checkout: intake: the ref prefix %q does not start with refs/ and end with /", in.RefPrefix)
	}
	if _, err := g.Run(ctx, in.Scratch, "check-ref-format", in.RefPrefix+"x"); err != nil {
		return fmt.Errorf("checkout: intake: the ref prefix %q: %w", in.RefPrefix, err)
	}
	for _, o := range in.Starts {
		if !oidPattern.MatchString(o) {
			return fmt.Errorf("checkout: intake: the start %q is not an oid", o)
		}
	}
	var errs []error
	for _, set := range [][]string{in.DestAlternates, in.ScratchAlternates} {
		for _, a := range set {
			if err := hostOnly(a, forbidden); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// hostOnly refuses an alternate that is not an absolute, clean path, holds a
// newline, or lies inside a forbidden directory, links resolved: an alternate in
// a place's clone is one the place writes.
func hostOnly(alt string, forbidden []string) error {
	if alt == "" || !filepath.IsAbs(alt) || filepath.Clean(alt) != alt || strings.ContainsAny(alt, "\n\x00") {
		return fmt.Errorf("checkout: intake: the alternate %q is not an absolute, clean path", alt)
	}
	under := resolvedPath(alt)
	for _, f := range forbidden {
		if contains(filepath.Clean(f), alt) || contains(resolvedPath(f), under) {
			return fmt.Errorf("checkout: intake: the alternate %s lies in %s, which a place writes", alt, f)
		}
	}
	return nil
}

// resolvedPath is p with its links resolved as far as p exists: the longest
// existing prefix is resolved and the rest is appended, so a path that does not
// exist yet is still placed.
func resolvedPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; cur = filepath.Dir(cur) {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		if cur == filepath.Dir(cur) {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}
