package checkout

// A derived place's return into state, and Bring: the work a derived place
// returned is held by the maker, checked, in a repository only the host writes,
// and brought into a running place on request. The design is docs/derive.md.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// returnedDir is the directory under a derived place's state directory that holds
// the repositories its return keeps: one bare repository for each clone.
const returnedDir = "returned"

// heldPrefix is where a derived place's returned heads are held in its returned
// repositories.
const heldPrefix = "refs/returned/"

// bringInDir is the directory in a place's clone that a bundle is written into
// before it is fetched, relative to the clone.
const bringInDir = ".git/workspace-in"

// holdReturned is the landing of a derived place's repository i: its saved bundle
// is taken, with its objects checked, into returned/<clone>.git, which leans on the
// person's objects alone, and the heads are recorded as the host listed them.
// Nothing is written to the person's repository. A refusal keeps the bundle, as a
// landing's does.
func (m *DockerMaker) holdReturned(ctx context.Context, dir string, mf *Manifest, i int) (Landed, error) {
	mr := mf.Repos[i]
	base := filepath.Base(mr.Clone)
	scratch := filepath.Join(dir, scratchDir, repoName(mr, i))
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return Landed{}, fmt.Errorf("checkout: scratch directory: %w", err)
	}
	var forbidden []string
	for _, r := range mf.Repos {
		forbidden = append(forbidden, r.Clone)
	}
	starts := startOIDs(mr.StartRefs, mr.StartHead)
	if mr.Snapshot != "" && !slices.Contains(starts, mr.Snapshot) {
		starts = append(starts, mr.Snapshot)
	}
	heads, err := takeBundle(ctx, m.o.Git, intake{
		Bundle:            mr.Bundle,
		Scratch:           scratch,
		Dest:              filepath.Join(dir, returnedDir, base+".git"),
		DestAlternates:    mr.Objects,
		ScratchAlternates: append(slices.Clone(mr.Objects), filepath.Join(dir, quarantineDir, base+".git", "objects")),
		RefPrefix:         heldPrefix,
		Starts:            starts,
	}, forbidden)
	if err != nil {
		if rerr := recordRepo(dir, mf, i, func(r *ManifestRepo) {
			r.Landed, r.Err, r.Retryable = false, err.Error(), !isTerminal(err)
		}); rerr != nil {
			return Landed{}, rerr
		}
		return Landed{}, nil
	}
	held := make([]HeldHead, len(heads))
	for k, h := range heads {
		held[k] = HeldHead{Ref: h.Ref, OID: h.OID}
	}
	if err := recordRepo(dir, mf, i, func(r *ManifestRepo) {
		r.Landed, r.Err, r.Retryable = true, "", false
		r.Returned = held
	}); err != nil {
		return Landed{}, err
	}
	return Landed{}, nil
}

// heldHead is the commit to report for a repository's held work: the head of the
// derived place's own branch when it has one, else the first head.
func heldHead(mr ManifestRepo) string {
	for _, h := range mr.Returned {
		if strings.HasPrefix(h.Ref, heldPrefix+"heads/"+derivedBranch) {
			return h.OID
		}
	}
	return mr.Returned[0].OID
}

// heldNotes names each head a repository's return holds.
func heldNotes(mr ManifestRepo) []string {
	var notes []string
	for _, h := range mr.Returned {
		notes = append(notes, fmt.Sprintf("checkout: %s: the work is held for Bring, not in the repository: %s at %s", mr.Path, strings.TrimPrefix(h.Ref, heldPrefix), h.OID))
	}
	return notes
}

// removeReturnedDerived ends a derived place that was returned: its directory,
// with the work it holds, is removed. It returns the notes naming the heads that
// were dropped, and false when the place is not a returned derived place of
// source (source "" for any). The caller holds the place's turn.
func (m *DockerMaker) removeReturnedDerived(ctx context.Context, id, source string) (notes []string, from string, handled bool, err error) {
	dir, err := m.placeDir(id)
	if err != nil {
		return nil, "", false, err
	}
	if _, serr := os.Stat(dir); serr != nil {
		return nil, "", false, nil
	}
	lock, err := LockDir(dir)
	if errors.Is(err, ErrLocked) {
		return nil, "", false, nil // held: a place that is running, or another call's
	}
	if err != nil {
		return nil, "", false, err
	}
	defer lock.Unlock()
	mf, err := ReadManifest(dir)
	if err != nil || mf.DerivedFrom == "" || !mf.Ended || mf.Abandoned || (source != "" && mf.DerivedFrom != source) {
		return nil, "", false, nil
	}
	notes = heldDropNotes(mf)
	if err := removeTree(dir); err != nil {
		return notes, mf.DerivedFrom, true, err
	}
	return notes, mf.DerivedFrom, true, nil
}

// heldDropNotes names each head a returned derived place holds, for a note that its
// work is dropped without having been brought.
func heldDropNotes(mf Manifest) []string {
	var notes []string
	for _, mr := range mf.Repos {
		for _, h := range mr.Returned {
			notes = append(notes, fmt.Sprintf("checkout: a derived place held %s at %s in %s, which was not brought, and is dropped", strings.TrimPrefix(h.Ref, heldPrefix), h.OID, mr.Path))
		}
	}
	return notes
}

// bringTimeout ends the in-place fetch of a Bring. It is a variable so a test can
// shorten it.
var bringTimeout = 10 * time.Minute

// BringScript fetches a bundle in a place's repository into the remote-tracking
// refs the rest of its arguments name, as refspecs, with the in-place git. Its
// first argument is the repository's directory, its second the bundle's path.
const BringScript = hostGit + `dir=$1 bundle=$2
shift 2
g -C "$dir" fetch --no-tags --no-write-fetch-head "$bundle" "$@"
`

// The docker maker is a Bringer.
var _ agentworkspace.Bringer = (*DockerMaker)(nil)

// bringRepo is one repository of a Bring: where its work is held, the refs to
// write in the place and the bundle's heads as the host listed them.
type bringRepo struct {
	path    string // the repository's path in the place
	clone   string // the into place's clone of it
	bundle  string // the host path of the bundle
	refspec []string
	refs    []agentworkspace.BroughtRef
}

// bringAsPattern is the form of a name the refs of a Bring are written under.
var bringAsPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// scrubbed is an error whose text names a derived place's id by none: what is returned
// to the parent must not teach it the child's id. It unwraps to the error it was made
// from, so errors.Is and errors.As see through it.
type scrubbed struct {
	msg string
	err error
}

func (e *scrubbed) Error() string { return e.msg }
func (e *scrubbed) Unwrap() error { return e.err }

// scrubErr is err with each of ids replaced by "the derived place" in its text.
func scrubErr(err error, ids ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, id := range ids {
		msg = strings.ReplaceAll(msg, id, "<derived place>")
	}
	if msg == err.Error() {
		return err
	}
	return &scrubbed{msg: msg, err: err}
}

// scrubText is the same for a note.
func scrubText(s string, ids ...string) string {
	for _, id := range ids {
		s = strings.ReplaceAll(s, id, "<derived place>")
	}
	return s
}

// BringCheckScript prints, for each ref after its first argument (a repository's
// directory), "<ref> <oid>" with the commit the ref names in that repository, or
// "<ref> -" when it names none. It is the check of a repeated Bring.
const BringCheckScript = hostGit + `dir=$1
shift
for ref do
	oid=$(g -C "$dir" rev-parse --verify -q "$ref^{commit}") || oid=-
	printf '%s %s\n' "$ref" "$oid"
done
`

// The docker maker is a BringerAs.
var _ agentworkspace.BringerAs = (*DockerMaker)(nil)

// Bring is BringAs with the place's own id as the name.
func (m *DockerMaker) Bring(ctx context.Context, into, from string) (agentworkspace.Brought, error) {
	return m.BringAs(ctx, into, from, from)
}

// BringAs brings the work the returned derived place from holds into the running
// place into, as remote-tracking refs refs/remotes/derived/<as>/<branch> in each
// repository, and nowhere else. Merging is the agent's. into must be a running
// clone-mode place that holds every repository from holds work for. The refs and oids
// it reports are the bundle's heads as the host listed them, not what the place says.
// Host git runs only in the returned repositories, which only the host writes.
//
// Once every repository is brought, the heads are recorded in the manifest and the
// returned repositories are removed. A repeated call with the same into and as reads
// the record, asks the place whether each ref is still there at its oid (Brought.Missing
// names those that are not) and writes nothing. Errors do not name from.
func (m *DockerMaker) BringAs(ctx context.Context, into, from, as string) (agentworkspace.Brought, error) {
	out, err := m.bringAs(ctx, into, from, as)
	return out, scrubErr(err, from)
}

func (m *DockerMaker) bringAs(ctx context.Context, into, from, as string) (agentworkspace.Brought, error) {
	if !placeIDPattern.MatchString(into) || !placeIDPattern.MatchString(from) {
		return agentworkspace.Brought{}, errors.New("checkout: a place id is not twelve lowercase hex digits")
	}
	if !bringAsPattern.MatchString(as) {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: the name %q is not [a-z0-9][a-z0-9-]{0,31}", as)
	}
	if into == from {
		return agentworkspace.Brought{}, errors.New("checkout: a place is not brought into itself")
	}
	// Lock order. Ending a source (returnPlace, abandonPlace) holds the source's
	// turn and then takes the turn of each place derived from it (endChildren), so
	// the order is the source's turn first, its derived places after. Bring takes the
	// turn of into alone, which is never a returned derived place. The place from,
	// which is returned, is guarded by its directory's lock (below) against
	// removeReturnedDerived, which takes the same lock without waiting: whichever
	// holds it first wins, and the other sees the place held or gone.
	release, err := m.takeTurn(ctx, into)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	defer release()

	fromDir, err := m.placeDir(from)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	lock, err := LockDir(fromDir)
	if errors.Is(err, os.ErrNotExist) {
		return agentworkspace.Brought{}, m.goneError(from, fmt.Errorf("checkout: place %s does not exist: %w", from, err))
	}
	if errors.Is(err, ErrLocked) {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is not a returned derived place: it is held, so it is running", from)
	}
	if err != nil {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s: %w", from, err)
	}
	defer lock.Unlock()
	fmf, err := ReadManifest(fromDir)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	if fmf.DerivedFrom == "" || !fmf.Ended {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is not a returned derived place", from)
	}
	var held []ManifestRepo
	for _, r := range fmf.Repos {
		if len(r.Returned) > 0 {
			held = append(held, r)
		}
	}
	if len(held) == 0 {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s holds no work", from)
	}

	lp, imf, err := m.place(ctx, into)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	switch {
	case !imf.Made:
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is not made", into)
	case imf.Mode == rwModeName:
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is in rw mode: its .git is the person's, so work is not brought into it", into)
	case imf.Returning || imf.Rerun || imf.Abandoning || imf.Abandoned || imf.Ended:
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is being returned or has ended", into)
	case lp.c == nil || lp.ended:
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is not running", into)
	}
	if fmf.Brought && len(fmf.BroughtRefs) > 0 {
		return m.repeatBring(ctx, lp, imf, fmf, fromDir, into, as)
	}
	intoDir, err := m.placeDir(into)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	tmp, err := os.MkdirTemp(intoDir, "bring-")
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	defer os.RemoveAll(tmp)

	var repos []bringRepo
	for _, h := range held {
		var target *ManifestRepo
		for k := range imf.Repos {
			if imf.Repos[k].Path == h.Path && imf.Repos[k].Clone != "" {
				target = &imf.Repos[k]
			}
		}
		if target == nil {
			return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s holds no repository %s, which the derived place has work for", into, h.Path)
		}
		br, err := m.bundleHeld(ctx, fromDir, tmp, as, h, *target)
		if err != nil {
			return agentworkspace.Brought{}, err
		}
		repos = append(repos, br)
	}

	var out agentworkspace.Brought
	for _, br := range repos {
		if err := bringIn(ctx, lp, br); err != nil {
			return out, err
		}
		out.Repos = append(out.Repos, agentworkspace.BroughtRepo{Path: relTo(imf.Location, br.path), Refs: br.refs})
	}
	// The held work is brought: the record is kept, and the held repositories stay
	// so a repeat bring can write back a ref the parent lost. The record comes first,
	// so a failure after it leaves a record and the data, never a record that claims
	// data it freed. The disk is bounded by freeing the oldest brought places beyond
	// MaxBroughtKept.
	if err := UpdateManifest(fromDir, func(d *Manifest) {
		d.Brought, d.BroughtRefs, d.BroughtInto, d.BroughtAs, d.BroughtAt = true, out.Repos, into, as, time.Now().UTC()
	}); err != nil {
		return out, err
	}
	m.freeOldBrought(fmf.DerivedFrom, from)
	return out, nil
}

// freeOldBrought frees the held repositories of the brought children of the place
// parent beyond the newest MaxBroughtKept (current, which was just brought, counts and
// is kept first). A freed place keeps its record of heads. Each is marked freed in its
// manifest before its files go, so a record never claims data that is gone. A place
// that is held by another call is skipped, to be freed by a later bring.
func (m *DockerMaker) freeOldBrought(parent, current string) {
	pdir, err := m.placeDir(parent)
	if err != nil {
		return
	}
	pmf, err := ReadManifest(pdir)
	if err != nil {
		return
	}
	type kept struct {
		id string
		at time.Time
	}
	var all []kept
	for _, did := range pmf.Derived {
		ddir, err := m.placeDir(did)
		if err != nil {
			continue
		}
		mf, err := ReadManifest(ddir)
		if err != nil || !mf.Brought || mf.Freed {
			continue
		}
		all = append(all, kept{did, mf.BroughtAt})
	}
	slices.SortFunc(all, func(a, b kept) int { return b.at.Compare(a.at) }) // newest first
	for i, k := range all {
		if i < m.o.MaxBroughtKept || k.id == current {
			continue
		}
		ddir, _ := m.placeDir(k.id)
		lock, err := LockDir(ddir)
		if err != nil {
			continue
		}
		if err := UpdateManifest(ddir, func(d *Manifest) { d.Freed = true }); err == nil {
			removeTree(filepath.Join(ddir, returnedDir))
		}
		lock.Unlock()
	}
}

// repeatBring answers a bring of work that was brought before. It asks the place whether
// each recorded ref is there at its oid. A repository with refs that are missing or
// changed has all its heads fetched again from the held repository, when that is still
// held, and the refs written again are named in Rewritten; when the held repository was
// freed they are named in Missing. fromDir's lock is held by the caller.
func (m *DockerMaker) repeatBring(ctx context.Context, lp *livePlace, imf, fmf Manifest, fromDir, into, as string) (agentworkspace.Brought, error) {
	out, bad, err := m.checkBrought(ctx, lp, imf, fmf, into, as)
	if err != nil || len(bad) == 0 {
		return out, err
	}
	refetch := !fmf.Freed
	if refetch {
		if _, serr := os.Stat(filepath.Join(fromDir, returnedDir)); serr != nil {
			refetch = false
		}
	}
	if !refetch {
		for _, p := range slices.Sorted(maps.Keys(bad)) {
			for _, r := range bad[p] {
				out.Missing = append(out.Missing, p+": "+r)
			}
		}
		return out, nil
	}
	intoDir, err := m.placeDir(into)
	if err != nil {
		return out, err
	}
	tmp, err := os.MkdirTemp(intoDir, "bring-")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(tmp)
	for _, p := range slices.Sorted(maps.Keys(bad)) {
		var h, target *ManifestRepo
		for k := range fmf.Repos {
			if relTo(fmf.Location, fmf.Repos[k].Path) == p && len(fmf.Repos[k].Returned) > 0 {
				h = &fmf.Repos[k]
			}
		}
		for k := range imf.Repos {
			if relTo(imf.Location, imf.Repos[k].Path) == p && imf.Repos[k].Clone != "" {
				target = &imf.Repos[k]
			}
		}
		if h == nil || target == nil {
			for _, r := range bad[p] {
				out.Missing = append(out.Missing, p+": "+r)
			}
			continue
		}
		br, err := m.bundleHeld(ctx, fromDir, tmp, as, *h, *target)
		if err != nil {
			return out, err
		}
		if err := bringIn(ctx, lp, br); err != nil {
			return out, err
		}
		for _, r := range bad[p] {
			out.Rewritten = append(out.Rewritten, p+": "+r)
		}
	}
	return out, nil
}

// checkBrought answers a repeated bring from the record: it asks the place, in each
// repository, whether the recorded refs are there at the recorded oids, and names those
// that are not. It writes nothing.
func (m *DockerMaker) checkBrought(ctx context.Context, ex placeExec, imf, fmf Manifest, into, as string) (out agentworkspace.Brought, bad map[string][]string, err error) {
	if fmf.BroughtInto != into || fmf.BroughtAs != as {
		return agentworkspace.Brought{}, nil, fmt.Errorf("checkout: the work was brought into place %s as %q: it is not brought again elsewhere or under another name", fmf.BroughtInto, fmf.BroughtAs)
	}
	out = agentworkspace.Brought{Repos: slices.Clone(fmf.BroughtRefs)}
	bad = map[string][]string{}
	for _, br := range fmf.BroughtRefs {
		var target *ManifestRepo
		for k := range imf.Repos {
			if relTo(imf.Location, imf.Repos[k].Path) == br.Path && imf.Repos[k].Clone != "" {
				target = &imf.Repos[k]
			}
		}
		if target == nil {
			for _, r := range br.Refs {
				bad[br.Path] = append(bad[br.Path], r.Name)
			}
			continue
		}
		argv := []string{"/bin/sh", "-c", BringCheckScript, "sh", target.Path}
		for _, r := range br.Refs {
			argv = append(argv, r.Name)
		}
		cctx, cancel := context.WithTimeout(ctx, bringTimeout)
		stdout, _, exit, err := ex.Exec(cctx, argv, nil, "", nil)
		cancel()
		if err != nil || exit != 0 {
			return agentworkspace.Brought{}, nil, fmt.Errorf("checkout: check the brought refs in %s: exit %d, %v", br.Path, exit, err)
		}
		have := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(stdout)), "\n") {
			if ref, oid, ok := strings.Cut(line, " "); ok {
				have[ref] = oid
			}
		}
		for _, r := range br.Refs {
			if have[r.Name] != r.OID {
				bad[br.Path] = append(bad[br.Path], r.Name)
			}
		}
	}
	return out, bad, nil
}

// bundleHeld makes the bundle of the heads the derived place from holds for h,
// against the start head of the into place's clone, and lists its heads on the
// host. Host git runs in the returned repository alone.
func (m *DockerMaker) bundleHeld(ctx context.Context, fromDir, tmp, as string, h, target ManifestRepo) (bringRepo, error) {
	repo := filepath.Join(fromDir, returnedDir, filepath.Base(h.Clone)+".git")
	file := filepath.Join(tmp, filepath.Base(h.Clone)+".bundle")
	refs := make([]string, len(h.Returned))
	for i, r := range h.Returned {
		refs[i] = r.Ref
	}
	args := append([]string{"bundle", "create", file}, refs...)
	_, err := m.o.Git.Run(ctx, repo, append(slices.Clone(args), "--not", target.StartHead)...)
	if err != nil {
		// A start head the returned repository cannot see: a full bundle.
		if _, err2 := m.o.Git.Run(ctx, repo, args...); err2 != nil {
			return bringRepo{}, fmt.Errorf("checkout: bundle the work held for %s: %w", h.Path, errors.Join(err, err2))
		}
	}
	listed, err := m.o.Git.Run(ctx, repo, "bundle", "list-heads", file)
	if err != nil {
		return bringRepo{}, fmt.Errorf("checkout: list the bundle's heads: %w", err)
	}
	br := bringRepo{path: target.Path, clone: target.Clone, bundle: file}
	for _, line := range strings.Split(strings.TrimSpace(string(listed)), "\n") {
		oid, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || !oidPattern.MatchString(oid) || !strings.HasPrefix(ref, heldPrefix) {
			return bringRepo{}, fmt.Errorf("checkout: the bundle lists %q, not a held head", line)
		}
		dest := "refs/remotes/derived/" + as + "/" + bringName(strings.TrimPrefix(ref, heldPrefix))
		br.refspec = append(br.refspec, "+"+ref+":"+dest)
		br.refs = append(br.refs, agentworkspace.BroughtRef{Name: dest, OID: oid})
	}
	if len(br.refs) == 0 {
		return bringRepo{}, fmt.Errorf("checkout: nothing to bring for %s", h.Path)
	}
	return br, nil
}

// bringName is the name a held head takes under refs/remotes/derived/<from>/: a
// branch keeps its name, and a detached head is named detached/<n>.
func bringName(key string) string {
	if rest, ok := strings.CutPrefix(key, "heads/"); ok {
		return rest
	}
	return "detached/" + strings.TrimPrefix(key, "workspace-detached/")
}

// bringIn writes the bundle of br into the place's clone through an os.Root, runs
// the in-place fetch, and removes the file again, also on failure. The file is
// created exclusively and without blocking, so a link, a FIFO or a file the place
// put there is refused, never followed or waited on.
func bringIn(ctx context.Context, ex placeExec, br bringRepo) (err error) {
	root, err := os.OpenRoot(br.clone)
	if err != nil {
		return fmt.Errorf("checkout: bring into %s: %w", br.path, err)
	}
	defer root.Close()
	if fi, serr := root.Lstat(bringInDir); serr == nil {
		if !fi.IsDir() {
			return fmt.Errorf("checkout: bring into %s: %s is not a directory", br.path, bringInDir)
		}
	} else if errors.Is(serr, os.ErrNotExist) {
		if err := root.Mkdir(bringInDir, 0o700); err != nil {
			return fmt.Errorf("checkout: bring into %s: %w", br.path, err)
		}
	} else {
		return fmt.Errorf("checkout: bring into %s: %w", br.path, serr)
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	name := hex.EncodeToString(id[:]) + ".bundle"
	rel := bringInDir + "/" + name
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return fmt.Errorf("checkout: bring into %s: %w", br.path, err)
	}
	defer func() {
		if rerr := root.Remove(rel); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
	}()
	src, err := os.Open(br.bundle)
	if err != nil {
		f.Close()
		return err
	}
	_, cerr := io.Copy(f, src)
	src.Close()
	if cerr = errors.Join(cerr, f.Close()); cerr != nil {
		return fmt.Errorf("checkout: bring into %s: write the bundle: %w", br.path, cerr)
	}
	argv := append([]string{"/bin/sh", "-c", BringScript, "sh", br.path, br.path + "/" + rel}, br.refspec...)
	fctx, cancel := context.WithTimeout(ctx, bringTimeout)
	defer cancel()
	_, stderr, exit, xerr := ex.Exec(fctx, argv, nil, "", nil)
	if terr := timedOut(ctx, fctx, "the fetch into "+br.path, bringTimeout); terr != nil {
		return terr
	}
	if xerr != nil {
		return fmt.Errorf("checkout: bring into %s: %w", br.path, xerr)
	}
	if exit != 0 {
		return fmt.Errorf("checkout: bring into %s: the fetch exited %d: %s", br.path, exit, lastLine(string(stderr)))
	}
	return nil
}
