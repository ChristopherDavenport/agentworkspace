package checkout

// This file lands a bundle a place's return carried into the person's
// repository. Nothing moves until the bundle's objects have passed a
// quarantine: a bare repository whose object store borrows the person's,
// unbundled into, with the heads fetched from it under fsck. The steps are
// docs/checkout.md's Return, steps 3 to 8, ported from dax's branchback.go and
// checkout.go (#283).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
)

// LandRequest is one repository's landing: the bundle its return carried, the
// place it came from, and what the place started from.
type LandRequest struct {
	Repo        string            // the person's repository (its top directory)
	Bundle      string            // the bundle file
	ID          string            // the place id, used in workspace/<id>/...
	StartHead   string            // the commit HEAD was at when the place started (the manifest's StartHead)
	StartBranch string            // the full ref HEAD named at the start, such as refs/heads/main; "" when detached
	StartRefs   map[string]string // ref name -> oid at the start (from the manifest)
	From        []string          // branch names given in MakeRequest.From for this repo
	Scratch     string            // a directory for the quarantine repo, removed after
}

// Landed is what landing one bundle made. Repo is the repository's part of the
// return, with Path left for the caller to set. Review lists what a person must
// look at, Refs each head that landed, and Notes what was changed or left out
// on the way.
type Landed struct {
	Repo   agentworkspace.ReturnedRepo
	Review []agentworkspace.ReviewItem
	Refs   []LandedRef
	Notes  []string
}

// LandedRef is one head of the bundle that landed. Name is the bundle's ref,
// Branch the branch it landed on, without refs/heads/, Old the oid that branch
// held before ("" for a new branch), and New the oid it now holds.
type LandedRef struct {
	Name   string `json:"name"`
	Branch string `json:"branch"`
	Old    string `json:"old,omitempty"`
	New    string `json:"new"`
}

// gitlinkMode is the mode git gives a submodule's entry in a tree.
const gitlinkMode = "160000"

// zeroOID is the name git gives "no object": the old value of a ref that must
// not exist yet.
var zeroOID = strings.Repeat("0", 40)

var (
	oidPattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	landIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	nameCharset   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// stop ends one repository's landing. A terminal stop is a refusal: the bundle
// is kept, and a retry would meet the same refusal. A retryable stop is a
// failure a later Return may get past.
type stop struct {
	msg      string
	terminal bool
}

// Error is the stop's message, which names the refusal or failure.
func (s *stop) Error() string { return s.msg }

// refusef is a terminal stop with the message format and args.
func refusef(format string, args ...any) error {
	return &stop{msg: "checkout: " + fmt.Sprintf(format, args...), terminal: true}
}

// retry is a retryable stop that says err.
func retry(err error) error {
	return &stop{msg: "checkout: " + err.Error()}
}

// refusalWords are the words in a failed git call's standard error that refuse
// the work itself: an object check that failed (fsck's messages, and the
// "missing" lines git gives for an object its objects do not hold), or a bundle
// git could not read, including one whose pack is cut short ("early EOF").
// "missing" alone is not here, since a path or a branch name can hold it.
// "index-pack died" is not here either: git also says it when the disk is full.
var refusalWords = []string{
	"fsck error", "hasDotgit", "bad object", "error: object ", "error in object",
	"missing blob", "missing tree", "missing commit", "missing tag",
	"does not look like a v2 or v3 bundle", "unrecognized header",
	"lacks these prerequisite commits", "early EOF",
}

// refusesWork reports whether the failed git call err refused the work, by the
// standard error its message holds. Any other failure, such as a full disk, a
// ref lock or I/O, does not refuse it, and a retry may get past it.
func refusesWork(err error) bool {
	msg := err.Error()
	return slices.ContainsFunc(refusalWords, func(w string) bool { return strings.Contains(msg, w) })
}

// fault is the stop for a git call whose standard error can tell a refused
// object or bundle from an I/O failure: the unbundle and the fetch. A cancelled
// context is retryable, a failure that refuses the work is terminal, and any
// other failure is retryable.
func fault(ctx context.Context, err error, what string) error {
	switch {
	case ctx.Err() != nil:
		return retry(ctx.Err())
	case refusesWork(err):
		return refusef("%s: %v", what, err)
	}
	return retry(fmt.Errorf("%s: %w", what, err))
}

// bundleFault is the stop for a git call that reads the bundle's header or
// names a head's object in the quarantine. Our own pack step made the bundle,
// so a retry cannot help: whatever git says, the bundle is refused, unless the
// context has ended.
func bundleFault(ctx context.Context, err error, what string) error {
	if ctx.Err() != nil {
		return retry(ctx.Err())
	}
	return refusef("%s: %v", what, err)
}

// isTerminal reports whether err is a terminal stop.
func isTerminal(err error) bool {
	var s *stop
	return errors.As(err, &s) && s.terminal
}

// landHead is one head of a bundle the landing accepts.
type landHead struct {
	ref      string // the bundle's name: refs/heads/<name>, refs/workspace-detached/<n> or HEAD
	oid      string
	name     string // the branch's name in the bundle; "" when detached
	short    string // the name the head lands under: the name, sanitised, or HEAD-<7 of the oid>
	key      string // the head's name under refs/land/ in the quarantine, and its temporary ref's tail
	detached bool
}

// rawChange is one path a commit changes: its old and new modes, its status
// letter and the path.
type rawChange struct {
	oldMode, newMode, status, path string
}

// lander is one landing: the context, the host's git runner, the request with
// its paths made absolute, and the notes the landing has made.
type lander struct {
	ctx   context.Context
	g     *Git
	req   LandRequest
	notes []string
}

// Land lands the bundle in req.Bundle in the person's repository at req.Repo.
// It returns an error only when the request is wrong. Everything else is in
// the result: Repo.Err says why the repository did not land, Retryable whether
// another Return may get past it, and a terminal Err keeps the bundle, which
// Repo.Bundle then names. Refs say what did land, even beside an error.
//
// Land runs for one repository at a time. The caller must not land two
// repositories, or two worktrees of one, of the same place concurrently: they
// share refs/workspace-landing/<id>/.
func Land(ctx context.Context, g *Git, req LandRequest) (Landed, error) {
	given := req.Bundle
	if err := checkLandRequest(ctx, g, req); err != nil {
		return Landed{}, err
	}
	var err error
	if req.Repo, err = filepath.Abs(req.Repo); err != nil {
		return Landed{}, fmt.Errorf("checkout: land: %w", err)
	}
	if req.Bundle, err = filepath.Abs(req.Bundle); err != nil {
		return Landed{}, fmt.Errorf("checkout: land: %w", err)
	}
	if req.Scratch, err = filepath.Abs(req.Scratch); err != nil {
		return Landed{}, fmt.Errorf("checkout: land: %w", err)
	}
	l := &lander{ctx: ctx, g: g, req: req}
	var res Landed
	if err := l.land(&res); err != nil {
		res.Repo.Err = err.Error()
		res.Repo.Retryable = !isTerminal(err)
		if isTerminal(err) {
			res.Repo.Bundle = given
		}
	}
	res.Notes = l.notes
	return res, nil
}

// checkLandRequest reports a request that names no repository, bundle or
// scratch directory, a place id that is not a name a ref takes, or a start oid
// that is not an oid.
func checkLandRequest(ctx context.Context, g *Git, req LandRequest) error {
	switch {
	case req.Repo == "":
		return errors.New("checkout: land: no repository")
	case req.Bundle == "":
		return errors.New("checkout: land: no bundle")
	case req.Scratch == "":
		return errors.New("checkout: land: no scratch directory")
	case !landIDPattern.MatchString(req.ID):
		return fmt.Errorf("checkout: land: place id %q is not a name a ref takes", req.ID)
	}
	if fi, err := os.Stat(req.Scratch); err != nil || !fi.IsDir() {
		return fmt.Errorf("checkout: land: scratch %s is not a directory", req.Scratch)
	}
	if _, err := g.Run(ctx, req.Scratch, "check-ref-format", "refs/workspace-landing/"+req.ID+"/x"); err != nil {
		return fmt.Errorf("checkout: land: place id %q: %w", req.ID, err)
	}
	for ref, oid := range req.StartRefs {
		if oid != "" && !oidPattern.MatchString(oid) {
			return fmt.Errorf("checkout: land: the start of %s is %q, not an oid", ref, oid)
		}
	}
	if req.StartHead != "" && !oidPattern.MatchString(req.StartHead) {
		return fmt.Errorf("checkout: land: the start head is %q, not an oid", req.StartHead)
	}
	if req.StartBranch != "" && !strings.HasPrefix(req.StartBranch, "refs/heads/") {
		return fmt.Errorf("checkout: land: the start branch %q is not a refs/heads/ name", req.StartBranch)
	}
	return nil
}

// land runs the landing's steps in order and fills res as it goes. Each step
// that refuses or fails returns its stop.
func (l *lander) land(res *Landed) error {
	heads, err := l.listHeads()
	if err != nil {
		return err
	}
	if len(heads) == 0 {
		return refusef("the bundle holds no branch or detached head to land")
	}
	q := filepath.Join(l.req.Scratch, "q.git")
	defer os.RemoveAll(q)
	if err := l.quarantine(q, heads); err != nil {
		return err
	}
	starts, err := l.peelStarts(q, startOIDs(l.req.StartRefs, l.req.StartHead))
	if err != nil {
		return err
	}
	changes, err := l.rangeChanges(q, heads, starts)
	if err != nil {
		return err
	}
	if err := l.checkGitlinks(q, changes, starts); err != nil {
		return err
	}
	if res.Review, err = l.review(q, heads, changes); err != nil {
		return err
	}

	prefix := "refs/workspace-landing/" + l.req.ID + "/"
	if err := dropRefs(l.ctx, l.g, l.req.Repo, prefix); err != nil {
		return retry(err)
	}
	defer l.dropTemporary(prefix)
	if err := l.fetchHeads(q, heads, prefix); err != nil {
		return err
	}

	checked, err := checkedOutBranches(l.ctx, l.g, l.req.Repo)
	if err != nil {
		return retry(err)
	}
	fromOld, err := l.preflightFrom(heads, checked)
	if err != nil {
		return err
	}
	for _, h := range heads {
		ref, err := l.landHead(h, checked, fromOld)
		if err != nil {
			return err
		}
		res.Refs = append(res.Refs, ref)
	}
	return l.summarize(res, heads, starts)
}

// listHeads reads the bundle's heads with git bundle list-heads, in the
// scratch directory. A branch or a detached head is kept, with its name
// sanitised when it needs it; any other ref is left out with a note.
func (l *lander) listHeads() ([]landHead, error) {
	out, err := l.g.Run(l.ctx, l.req.Scratch, "bundle", "list-heads", l.req.Bundle)
	if err != nil {
		return nil, bundleFault(l.ctx, err, "the bundle does not list its heads")
	}
	var heads []landHead
	seen := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || !oidPattern.MatchString(f[0]) {
			return nil, refusef("the bundle lists %q, not an oid and a ref", line)
		}
		h, ok, err := l.headOf(f[0], f[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		h = l.unique(h, seen)
		seen[h.key] = h.ref
		heads = append(heads, h)
	}
	return heads, nil
}

// headOf is the landing head for the bundle's ref at oid. ok is false for a
// ref that does not land.
func (l *lander) headOf(oid, ref string) (landHead, bool, error) {
	switch {
	case ref == "HEAD":
		return landHead{ref: ref, oid: oid, short: "HEAD-" + oid[:7], key: "HEAD", detached: true}, true, nil
	case strings.HasPrefix(ref, "refs/heads/"):
		name := strings.TrimPrefix(ref, "refs/heads/")
		short, err := l.cleanName("refs/heads/", name)
		if err != nil {
			return landHead{}, false, err
		}
		return landHead{ref: ref, oid: oid, name: name, short: short, key: "heads/" + short}, true, nil
	case strings.HasPrefix(ref, "refs/workspace-detached/"):
		n := strings.TrimPrefix(ref, "refs/workspace-detached/")
		clean, err := l.cleanName("refs/workspace-detached/", n)
		if err != nil {
			return landHead{}, false, err
		}
		return landHead{ref: ref, oid: oid, short: "HEAD-" + oid[:7], key: "workspace-detached/" + clean, detached: true}, true, nil
	case strings.HasPrefix(ref, stashRefPrefix) && isDigits(strings.TrimPrefix(ref, stashRefPrefix)):
		// A stash the pack made lands as a branch of its own, by its index; it is
		// not a head the person's HEAD moves to (summarize skips it).
		n := strings.TrimPrefix(ref, stashRefPrefix)
		return landHead{ref: ref, oid: oid, short: "stash/" + n, key: "agentworkspace-stash/" + n}, true, nil
	}
	l.notes = append(l.notes, fmt.Sprintf("checkout: the bundle's %s is neither a branch nor a detached head, so it does not land", ref))
	return landHead{}, false, nil
}

// unique gives h a key that no earlier head in seen holds. Sanitising can make
// two names the same (x@y and x-y), so a later head whose key is taken takes a
// -2, -3 suffix on its key and, for a branch, on its landing name, with a note.
// seen maps each key to the bundle ref that holds it.
func (l *lander) unique(h landHead, seen map[string]string) landHead {
	if _, dup := seen[h.key]; !dup {
		return h
	}
	key, short := h.key, h.short
	for n := 2; ; n++ {
		suffix := "-" + strconv.Itoa(n)
		if _, dup := seen[key+suffix]; dup {
			continue
		}
		h.key = key + suffix
		if !h.detached {
			h.short = short + suffix
		}
		l.notes = append(l.notes, fmt.Sprintf("checkout: the bundle's ref %s has the same name as %s once sanitised, so it is kept under the name %s", h.ref, seen[key], h.key))
		return h
	}
}

// cleanName is name as a branch or detached name the landing takes. A name
// that is already in the landing charset and that git takes is returned as it
// is. Any other is sanitised, and a note names the change. prefix is the ref
// name's start, which git checks the whole name with.
func (l *lander) cleanName(prefix, name string) (string, error) {
	if nameCharset.MatchString(name) {
		ok, err := l.refOK(prefix + name)
		if err != nil {
			return "", err
		}
		if ok {
			return name, nil
		}
	}
	clean := sanitizeName(name)
	if clean == "" || !nameCharset.MatchString(clean) {
		return "", refusef("the bundle's ref %s has no name a branch takes", prefix+name)
	}
	ok, err := l.refOK(prefix + clean)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", refusef("the bundle's ref %s has no name a branch takes", prefix+name)
	}
	l.notes = append(l.notes, fmt.Sprintf("checkout: the bundle's ref %s lands as %s: git's ref rules and the landing charset do not take its name as it is", prefix+name, prefix+clean))
	return clean, nil
}

// sanitizeName turns name into one the landing charset takes. Each byte outside
// the charset becomes "-", a run of "-", "." or "/" is one of it, a component
// that starts with "." loses the dot, and leading and trailing "-", "." and "/"
// are removed, with a trailing ".lock" too.
func sanitizeName(name string) string {
	var out []byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '/' || c == '-') {
			c = '-'
		}
		if n := len(out); n > 0 && out[n-1] == c && (c == '-' || c == '.' || c == '/') {
			continue
		}
		out = append(out, c)
	}
	s := string(out)
	for strings.Contains(s, "/.") {
		s = strings.ReplaceAll(s, "/.", "/")
	}
	for {
		t := strings.TrimSuffix(strings.Trim(s, "-./"), ".lock")
		if t == s {
			return s
		}
		s = t
	}
}

// refOK reports whether git takes ref as a full ref name. Only git's exit status
// 1 from check-ref-format says a name is bad. Any other failure, such as a
// signal that killed git, another exit status, a cancelled context or git that
// cannot run, is an error, so the repository stays retryable.
func (l *lander) refOK(ref string) (bool, error) {
	_, err := l.g.Run(l.ctx, l.req.Scratch, "check-ref-format", ref)
	switch {
	case err == nil:
		return true, nil
	case gitMissing(err):
		return false, nil
	}
	return false, retry(err)
}

// quarantine makes the bare repository q in the scratch directory, first
// removing any q left by an earlier attempt, so no stale ref or object is read.
// Its object store borrows the person's through an alternates file, the bundle
// is unbundled into it (which writes objects only), and each head is held there
// as refs/land/<key>. The template is empty, so no hook is copied in.
func (l *lander) quarantine(q string, heads []landHead) error {
	if err := os.RemoveAll(q); err != nil {
		return retry(err)
	}
	if _, err := l.g.Run(l.ctx, l.req.Scratch, "init", "--bare", "--quiet", "--template=", q); err != nil {
		return retry(err)
	}
	out, err := l.g.Run(l.ctx, l.req.Repo, "rev-parse", "--git-common-dir")
	if err != nil {
		return retry(err)
	}
	common := strings.TrimSpace(string(out))
	if !filepath.IsAbs(common) {
		common = filepath.Join(l.req.Repo, common)
	}
	alt := filepath.Join(q, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.Join(common, "objects")+"\n"), 0o644); err != nil {
		return retry(err)
	}
	if _, err := l.g.Run(l.ctx, q, "bundle", "unbundle", l.req.Bundle); err != nil {
		return fault(l.ctx, err, "the bundle does not unbundle")
	}
	for _, h := range heads {
		if _, err := l.g.Run(l.ctx, q, "update-ref", "refs/land/"+h.key, h.oid); err != nil {
			return bundleFault(l.ctx, err, "the bundle's "+h.ref+" is not an object it holds")
		}
	}
	return nil
}

// startOIDs is the distinct oids the start refs name and the start head, sorted.
func startOIDs(refs map[string]string, head string) []string {
	seen := map[string]bool{}
	var out []string
	for _, oid := range append(slices.Collect(maps.Values(refs)), head) {
		if oid != "" && !seen[oid] {
			seen[oid] = true
			out = append(out, oid)
		}
	}
	slices.Sort(out)
	return out
}

// peelStarts is each of the start oids peeled to the commit it names, sorted and
// distinct. An oid that does not peel to a commit, such as a tag of a blob or a
// tree, is left out: the commit-based steps cannot use it.
func (l *lander) peelStarts(q string, oids []string) ([]string, error) {
	var out []string
	for _, oid := range oids {
		c, err := l.g.Run(l.ctx, q, "rev-parse", "--verify", "--quiet", oid+"^{commit}")
		if err != nil {
			if l.ctx.Err() != nil {
				return nil, retry(l.ctx.Err())
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				continue
			}
			return nil, retry(err)
		}
		out = append(out, strings.TrimSpace(string(c)))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// rangeChanges is every path changed by a commit reachable from the heads and
// not from the start. diff-tree runs per commit with -m, so a merge's changes
// against each parent count, and --root covers a root commit.
func (l *lander) rangeChanges(q string, heads []landHead, starts []string) ([]rawChange, error) {
	args := []string{"rev-list"}
	for _, h := range heads {
		args = append(args, h.oid)
	}
	if len(starts) > 0 {
		args = append(args, "--not")
		args = append(args, starts...)
	}
	out, err := l.g.Run(l.ctx, q, args...)
	if err != nil {
		return nil, retry(err)
	}
	var changes []rawChange
	for _, c := range strings.Fields(string(out)) {
		raw, err := l.g.Run(l.ctx, q, "diff-tree", "-r", "-m", "--root", "--no-renames", "--no-commit-id", "-z", "--raw", c)
		if err != nil {
			return nil, retry(err)
		}
		cs, err := parseRaw(raw)
		if err != nil {
			return nil, retry(err)
		}
		changes = append(changes, cs...)
	}
	return changes, nil
}

// parseRaw reads the -z raw output of diff-tree: each change is its
// ":<old mode> <new mode> <old oid> <new oid> <status>" field and then its
// path, each ended by a NUL.
func parseRaw(out []byte) ([]rawChange, error) {
	fields := strings.Split(string(out), "\x00")
	var changes []rawChange
	for i := 0; i < len(fields); i++ {
		meta := fields[i]
		if meta == "" {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(meta, ":"))
		if !strings.HasPrefix(meta, ":") || len(f) != 5 {
			return nil, fmt.Errorf("checkout: diff-tree: %q is not a raw change", meta)
		}
		if i+1 >= len(fields) {
			return nil, fmt.Errorf("checkout: diff-tree: the change %q has no path", meta)
		}
		i++
		changes = append(changes, rawChange{oldMode: f[0], newMode: f[1], status: f[4], path: fields[i]})
	}
	return changes, nil
}

// checkGitlinks refuses the bundle when a commit adds a gitlink at a path that
// held none at the start. Moving an existing submodule's pointer is normal
// work and lands. The start's gitlinks are read only when a change adds one.
func (l *lander) checkGitlinks(q string, changes []rawChange, starts []string) error {
	var added []rawChange
	for _, c := range changes {
		if c.newMode == gitlinkMode && c.oldMode != gitlinkMode {
			added = append(added, c)
		}
	}
	if len(added) == 0 {
		return nil
	}
	atStart, err := l.gitlinksAt(q, starts)
	if err != nil {
		return err
	}
	for _, c := range added {
		if !atStart[c.path] {
			return refusef("the bundle adds a submodule (a gitlink) at %q, which had none at the start", c.path)
		}
	}
	return nil
}

// gitlinksAt is the set of paths that hold a gitlink in any of the start
// trees.
func (l *lander) gitlinksAt(q string, starts []string) (map[string]bool, error) {
	set := map[string]bool{}
	for _, s := range starts {
		out, err := l.g.Run(l.ctx, q, "ls-tree", "-r", "-z", s)
		if err != nil {
			return nil, retry(err)
		}
		for _, rec := range strings.Split(string(out), "\x00") {
			meta, p, ok := strings.Cut(rec, "\t")
			if !ok {
				continue
			}
			if f := strings.Fields(meta); len(f) == 3 && f[0] == gitlinkMode {
				set[p] = true
			}
		}
	}
	return set, nil
}

// review lists what a person must look at before the work lands: a committed
// hook manager's config, and a committed bare-repository layout. A layout is a
// directory that holds HEAD, objects/ and refs/, or a config beside a HEAD, in
// the tree of one of the heads. The directories checked are those above a
// changed path.
func (l *lander) review(q string, heads []landHead, changes []rawChange) ([]agentworkspace.ReviewItem, error) {
	var items []agentworkspace.ReviewItem
	seen := map[agentworkspace.ReviewItem]bool{}
	add := func(p, reason string) {
		item := agentworkspace.ReviewItem{Path: p, Reason: reason}
		if !seen[item] {
			seen[item] = true
			items = append(items, item)
		}
	}
	dirs := map[string]bool{"": true}
	for _, c := range changes {
		if c.status == "D" {
			continue
		}
		if reason, ok := hookConfig(c.path); ok {
			add(c.path, reason)
		}
		for d := path.Dir(c.path); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	trees, err := l.readTrees(q, heads)
	if err != nil {
		return nil, err
	}
	for _, d := range slices.Sorted(maps.Keys(dirs)) {
		if !slices.ContainsFunc(trees, func(t headTree) bool { return t.bareLayout(d) }) {
			continue
		}
		p := d
		if p == "" {
			p = "."
		}
		add(p, "the commits lay out a bare repository here (HEAD with objects/ and refs/, or config beside HEAD); git takes it for one once it is checked out")
	}
	return items, nil
}

// hookConfig says why a committed path is a hook manager's config, and whether
// it is one: a husky hook in a .husky directory at any depth, or a lefthook or
// pre-commit config at any depth.
func hookConfig(p string) (string, bool) {
	if slices.Contains(strings.Split(path.Dir(p), "/"), ".husky") {
		return "a husky hook: it runs on this person's commits", true
	}
	switch path.Base(p) {
	case "lefthook.yml", "lefthook.yaml", ".pre-commit-config.yaml":
		return "a hook manager's config: it runs its hooks on this person's commits", true
	}
	return "", false
}

// headTree is one head's tree as the review reads it: the type of each entry
// that is not a directory (blob or commit), by its path, and each directory
// that holds an entry. Git lists no empty directory, so a directory is there
// exactly when an entry lies under it.
type headTree struct {
	types map[string]string
	dirs  map[string]bool
}

// readTrees reads the tree of each head with one git ls-tree -r per head.
func (l *lander) readTrees(q string, heads []landHead) ([]headTree, error) {
	var trees []headTree
	for _, h := range heads {
		out, err := l.g.Run(l.ctx, q, "ls-tree", "-r", "--full-tree", "-z", h.oid)
		if err != nil {
			return nil, retry(err)
		}
		t := headTree{types: map[string]string{}, dirs: map[string]bool{}}
		for _, rec := range strings.Split(string(out), "\x00") {
			if rec == "" {
				continue
			}
			meta, p, ok := strings.Cut(rec, "\t")
			f := strings.Fields(meta)
			if !ok || len(f) != 3 {
				return nil, retry(fmt.Errorf("ls-tree: %q is not a tree entry", rec))
			}
			t.types[p] = f[1]
			for d := path.Dir(p); d != "."; d = path.Dir(d) {
				t.dirs[d] = true
			}
		}
		trees = append(trees, t)
	}
	return trees, nil
}

// bareLayout reports whether dir, in this tree, holds a bare repository's
// layout: HEAD as a file with objects/ and refs/ beside it, or HEAD and config
// as files beside each other.
func (t headTree) bareLayout(dir string) bool {
	head := t.types[path.Join(dir, "HEAD")]
	objects := t.dirs[path.Join(dir, "objects")]
	refs := t.dirs[path.Join(dir, "refs")]
	config := t.types[path.Join(dir, "config")]
	return head == "blob" && objects && refs || head == "blob" && config == "blob"
}

// fetchHeads fetches the quarantine's heads into the person's repository under
// prefix, with fsck on for the fetched objects, and checks that each arrived at
// its oid. The caller removes the temporary refs.
func (l *lander) fetchHeads(q string, heads []landHead, prefix string) error {
	args := []string{
		"-c", "fetch.fsckObjects=true",
		"-c", "transfer.fsckObjects=true",
		"fetch", "--no-tags", "--recurse-submodules=no", "--no-write-fetch-head",
		q, "refs/land/*:" + prefix + "*",
	}
	if _, err := l.g.Run(l.ctx, l.req.Repo, args...); err != nil {
		return fault(l.ctx, err, "the bundle's objects did not pass the fetch's checks")
	}
	for _, h := range heads {
		got, ok, err := l.revParse(prefix + h.key)
		if err != nil {
			return err
		}
		if !ok || got != h.oid {
			return refusef("the fetch did not bring %s at %s", h.ref, h.oid)
		}
	}
	return nil
}

// dropTemporary removes the temporary refs under prefix. It runs when the
// landing ends, so a failure is a note, not an error: the work has landed.
func (l *lander) dropTemporary(prefix string) {
	if err := dropRefs(context.WithoutCancel(l.ctx), l.g, l.req.Repo, prefix); err != nil {
		l.notes = append(l.notes, "checkout: could not drop the temporary refs under "+prefix+": "+err.Error())
	}
}

// checkedOutBranches is the set of branches (refs/heads/...) checked out in any
// worktree of the repository at repo.
func checkedOutBranches(ctx context.Context, g *Git, repo string) (map[string]bool, error) {
	listed, err := g.Run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	checked := map[string]bool{}
	for _, line := range strings.Split(string(listed), "\n") {
		if ref, ok := strings.CutPrefix(line, "branch "); ok {
			checked[ref] = true
		}
	}
	return checked, nil
}

// preflightFrom checks each From branch before any branch moves: the work must
// fast-forward it. It returns the branch's current oid for each From head, by
// the head's key. A From branch that is checked out, or gone from the
// repository, is not checked here: it lands under the place's name instead.
func (l *lander) preflightFrom(heads []landHead, checked map[string]bool) (map[string]string, error) {
	fromOld := map[string]string{}
	for _, h := range heads {
		if h.detached || !slices.Contains(l.req.From, h.name) || checked["refs/heads/"+h.name] {
			continue
		}
		old, ok, err := l.revParse("refs/heads/" + h.name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ff, err := l.isAncestor(old, h.oid)
		if err != nil {
			return nil, err
		}
		if !ff {
			return nil, refusef("branch %s moved in the repository after the place started, and the work does not fast-forward it", h.name)
		}
		fromOld[h.key] = old
	}
	return fromOld, nil
}

// landHead moves one head's branch to its oid and reports it. A From branch
// that is not checked out is fast-forwarded in place. Any other head takes the
// first free name under workspace/<id>/.
func (l *lander) landHead(h landHead, checked map[string]bool, fromOld map[string]string) (LandedRef, error) {
	if old, ok := fromOld[h.key]; ok {
		if err := l.update("refs/heads/"+h.name, h.oid, old); err != nil {
			return LandedRef{}, err
		}
		return LandedRef{Name: h.ref, Branch: h.name, Old: old, New: h.oid}, nil
	}
	base := "workspace/" + l.req.ID + "/" + h.short
	if !h.detached && slices.Contains(l.req.From, h.name) {
		if checked["refs/heads/"+h.name] {
			l.notes = append(l.notes, fmt.Sprintf("checkout: branch %s is checked out in a worktree of the repository, so the work lands as %s", h.name, base))
		} else {
			l.notes = append(l.notes, fmt.Sprintf("checkout: the resume branch %s was gone from the repository, so the work lands as %s and the branch is not made again", h.name, base))
		}
	}
	branch, old, err := l.place(base, h.oid, checked)
	if err != nil {
		return LandedRef{}, err
	}
	if err := l.update("refs/heads/"+branch, h.oid, old); err != nil {
		return LandedRef{}, err
	}
	ref := LandedRef{Name: h.ref, Branch: branch, New: h.oid}
	if old != zeroOID {
		ref.Old = old
	}
	return ref, nil
}

// place names the branch a head lands on: base, or the first of base-2 to
// base-99 that is free, or that no worktree has checked out and the head
// fast-forwards. It returns the branch's name and the oid it holds now, which is
// zeroOID for a new branch.
func (l *lander) place(base, oid string, checked map[string]bool) (string, string, error) {
	ok, err := l.refOK("refs/heads/" + base)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", refusef("the branch name %q is not one git takes", base)
	}
	for n := 1; n <= 99; n++ {
		branch := base
		if n > 1 {
			branch = base + "-" + strconv.Itoa(n)
		}
		ref := "refs/heads/" + branch
		old, ok, err := l.revParse(ref)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return branch, zeroOID, nil
		}
		if checked[ref] {
			continue
		}
		ff, err := l.isAncestor(old, oid)
		if err != nil {
			return "", "", err
		}
		if ff {
			return branch, old, nil
		}
	}
	return "", "", retry(fmt.Errorf("no free branch for %s: -2 to -99 are all taken", base))
}

// update moves ref to oid, and only from old: zeroOID means the ref must not
// exist yet.
func (l *lander) update(ref, oid, old string) error {
	if _, err := l.g.Run(l.ctx, l.req.Repo, "update-ref", ref, oid, old); err != nil {
		return retry(err)
	}
	return nil
}

// revParse is the oid ref names in the person's repository. ok is false when
// the ref does not exist.
func (l *lander) revParse(ref string) (string, bool, error) {
	out, err := l.g.Run(l.ctx, l.req.Repo, "rev-parse", "--verify", "--quiet", ref)
	if gitMissing(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, retry(err)
	}
	return strings.TrimSpace(string(out)), true, nil
}

// isAncestor reports whether old is an ancestor of oid in the person's
// repository.
func (l *lander) isAncestor(old, oid string) (bool, error) {
	_, err := l.g.Run(l.ctx, l.req.Repo, "merge-base", "--is-ancestor", old, oid)
	if gitMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, retry(err)
	}
	return true, nil
}

// summarize fills the repository's part of the return: the head of the start
// branch (or, when the start was detached, the detached head, or else the first
// head), its branch as it landed, its oid, and the commits the bundle brought,
// counted in the person's repository.
func (l *lander) summarize(res *Landed, heads []landHead, starts []string) error {
	pick := -1
	if l.req.StartBranch != "" {
		for i, h := range heads {
			if h.ref == l.req.StartBranch {
				pick = i
				break
			}
		}
	} else {
		for i, h := range heads {
			if h.detached {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		// The first head that is not a stash: a stash is named in the return's
		// note, not taken for the work the place ended on.
		for i, h := range heads {
			if !strings.HasPrefix(h.ref, stashRefPrefix) {
				pick = i
				break
			}
		}
	}
	if pick >= 0 {
		res.Repo.Branch = res.Refs[pick].Branch
		res.Repo.Head = heads[pick].oid
	}
	args := []string{"rev-list", "--count"}
	for _, h := range heads {
		args = append(args, h.oid)
	}
	if len(starts) > 0 {
		args = append(args, "--not")
		args = append(args, starts...)
	}
	out, err := l.g.Run(l.ctx, l.req.Repo, args...)
	if err != nil {
		return retry(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return retry(fmt.Errorf("checkout: rev-list --count: %w", err))
	}
	res.Repo.Commits = n
	return nil
}

// pullPrefix is a temporary ref prefix that no other pull shares:
// refs/workspace-pull/ and 16 random hex digits, then a slash.
func pullPrefix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "refs/workspace-pull/" + hex.EncodeToString(b[:]) + "/", nil
}

// dropRefs deletes every ref in repo under prefix.
func dropRefs(ctx context.Context, g *Git, repo, prefix string) error {
	listed, err := g.Run(ctx, repo, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return err
	}
	for _, ref := range strings.Fields(string(listed)) {
		if _, err := g.Run(ctx, repo, "update-ref", "-d", ref); err != nil {
			return err
		}
	}
	return nil
}

// FetchBundle fetches the single head of the bundle at bundle into
// refs/heads/branch of the repository at repo, through the same quarantine as
// Land. A branch already there moves only forward unless force, which allows a
// non-fast-forward. A branch checked out in any worktree of repo never moves,
// force or not, since moving it would leave that worktree behind, so the pull is
// refused. It returns the commit the branch had before ("" for a new branch). A
// bundle that names more than one commit is refused.
func FetchBundle(ctx context.Context, g *Git, repo, bundle, branch string, force bool) (before string, err error) {
	if _, err := g.Run(ctx, repo, "check-ref-format", "--branch", branch); err != nil {
		return "", fmt.Errorf("checkout: pull: branch %q: %w", branch, err)
	}
	checked, err := checkedOutBranches(ctx, g, repo)
	if err != nil {
		return "", fmt.Errorf("checkout: pull: %w", err)
	}
	if checked["refs/heads/"+branch] {
		return "", fmt.Errorf("checkout: pull: %s is checked out in a worktree of this repository, and a pull never moves it, even with --force; pull into another branch or check it out elsewhere", branch)
	}
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		return "", fmt.Errorf("checkout: pull: %w", err)
	}
	bundleAbs, err := filepath.Abs(bundle)
	if err != nil {
		return "", fmt.Errorf("checkout: pull: %w", err)
	}
	scratch, err := os.MkdirTemp("", "checkout-pull-")
	if err != nil {
		return "", fmt.Errorf("checkout: pull: %w", err)
	}
	defer os.RemoveAll(scratch)
	l := &lander{ctx: ctx, g: g, req: LandRequest{Repo: repoAbs, Bundle: bundleAbs, Scratch: scratch}}

	heads, err := l.listHeads()
	if err != nil {
		return "", err
	}
	if len(heads) == 0 {
		return "", refusef("the bundle holds no head to pull")
	}
	got := heads[0].oid
	for _, h := range heads {
		if h.oid != got {
			return "", refusef("the bundle holds more than one commit (%s and %s); a pull takes one head", got, h.oid)
		}
	}
	q := filepath.Join(scratch, "q.git")
	if err := l.quarantine(q, heads); err != nil {
		return "", err
	}
	prefix, err := pullPrefix()
	if err != nil {
		return "", fmt.Errorf("checkout: pull: %w", err)
	}
	defer func() {
		if derr := dropRefs(context.WithoutCancel(ctx), g, repoAbs, prefix); derr != nil {
			err = errors.Join(err, fmt.Errorf("checkout: pull: %w", derr))
		}
	}()
	if err := l.fetchHeads(q, heads, prefix); err != nil {
		return "", err
	}

	ref := "refs/heads/" + branch
	before, ok, err := l.revParse(ref)
	if err != nil {
		return "", err
	}
	if !ok {
		before = ""
	}
	if before != "" && before != got && !force {
		ff, err := l.isAncestor(before, got)
		if err != nil {
			return before, err
		}
		if !ff {
			return before, fmt.Errorf("checkout: pull: %s has commits the bundle's head does not; give --force to replace it, or --branch another", branch)
		}
	}
	old := before
	if old == "" {
		old = zeroOID
	}
	if err := l.update(ref, got, old); err != nil {
		return before, err
	}
	return before, nil
}
