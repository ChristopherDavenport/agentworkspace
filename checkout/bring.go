package checkout

// A derived place's return into state, and Bring: the work a derived place
// returned is held by the maker, checked, in a repository only the host writes,
// and brought into a running place on request (or landed, held.go). The design is
// docs/derive.md.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

// broughtPrefix is where a bring writes its branches in a place: branches, so the
// place's own return carries them.
const broughtPrefix = "refs/heads/brought/"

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

// removeReturnedDerived ends a returned derived place that holds work
// (childState), as endDerived does. It returns the notes naming the heads that
// were dropped and what is kept, and false for any other place: one that is over is left as a plain
// place's is, with what it keeps. The caller holds the place's turn.
func (m *DockerMaker) removeReturnedDerived(ctx context.Context, id string) (notes []string, handled bool, err error) {
	dir, err := m.placeDir(id)
	if err != nil {
		return nil, false, err
	}
	if _, serr := os.Stat(dir); serr != nil {
		return nil, false, nil
	}
	lock, err := LockDir(dir)
	if errors.Is(err, ErrLocked) {
		return nil, false, nil // held: a place that is running, or another call's
	}
	if err != nil {
		return nil, false, err
	}
	defer lock.Unlock()
	mf, err := ReadManifest(dir)
	if err != nil || mf.DerivedFrom == "" {
		return nil, false, nil
	}
	if st, _ := childState(mf); st != agentworkspace.StateHeld {
		return nil, false, nil
	}
	kept, err := m.endDerived(ctx, id, dir, mf, endHeldDropped)
	return append(heldDropNotes(mf), kept...), true, err
}

// heldDropNotes names each head a returned derived place holds, for a note that its
// work is dropped without having been brought or landed.
func heldDropNotes(mf Manifest) []string {
	var notes []string
	for _, mr := range mf.Repos {
		if mr.LandedHead != "" {
			continue
		}
		for _, h := range mr.Returned {
			notes = append(notes, fmt.Sprintf("checkout: a derived place held %s at %s in %s, which was not brought, and is dropped", strings.TrimPrefix(h.Ref, heldPrefix), h.OID, mr.Path))
		}
	}
	return notes
}

// bringTimeout ends the in-place fetch of a Bring. It is a variable so a test can
// shorten it.
var bringTimeout = 10 * time.Minute

// BringScript fetches a bundle in a place's repository into the branches the rest
// of its arguments name, as refspecs, with the in-place git, and prints the commit
// each then names, or "-". Its first argument is the repository's directory, its
// second the bundle's path. A refspec has no "+", so a branch already there moves
// only forward.
const BringScript = hostGit + `dir=$1 bundle=$2
shift 2
g -C "$dir" fetch --no-tags --no-write-fetch-head "$bundle" "$@" || exit
for spec do g -C "$dir" rev-parse -q --verify "${spec#*:}^{commit}" || echo -; done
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

// The docker maker is a BringerAs.
var _ agentworkspace.BringerAs = (*DockerMaker)(nil)

// Bring is BringAs with the place's own id as the name.
func (m *DockerMaker) Bring(ctx context.Context, into, from string) (agentworkspace.Brought, error) {
	return m.BringAs(ctx, into, from, from)
}

// BringAs brings the work the returned derived place from holds into the running
// place into, as branches brought/<as>/<branch> in each repository, and nowhere
// else. Merging is the agent's; into's own return carries what it has not merged.
// into must be a running clone-mode place that holds every repository from holds
// work for. A branch of that name that the work does not contain is never moved: the
// bring fails. The refs and oids it reports are the bundle's heads as the host listed
// them. Host git runs only in the returned repositories, which only the host writes.
//
// Once every branch is read back from into, from is over: the manifest records the
// bring, and then the held work goes. Until then a bring that fails can be run
// again. A second bring is ErrPlaceGone, saying when and where the work went.
// Errors do not name from.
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
	// Bring takes the turn of into alone, which is never a returned derived place.
	// The place from, which is returned, is guarded by its directory's lock (below)
	// against removeReturnedDerived, Drop, LandHeld and a sweep, which take the same
	// lock without waiting: whichever holds it first wins, and the others see the
	// place held or gone.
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
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s is not a returned derived place: it is locked, so it is running or another call is using it", from)
	}
	if err != nil {
		return agentworkspace.Brought{}, fmt.Errorf("checkout: place %s: %w", from, err)
	}
	defer lock.Unlock()
	fmf, err := ReadManifest(fromDir)
	if err != nil {
		return agentworkspace.Brought{}, err
	}
	if fmf.Brought {
		return agentworkspace.Brought{}, fmt.Errorf("%w: %s", agentworkspace.ErrPlaceGone, broughtText(fmf))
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
	// Every ref was read back from into. The record comes first and then the held
	// work goes: a process that dies between leaves the record, and a sweep removes
	// what is left.
	if err := UpdateManifest(fromDir, func(d *Manifest) {
		d.Brought, d.BroughtInto, d.BroughtAs, d.BroughtAt, d.BroughtRefs = true, into, as, time.Now().UTC(), nil
	}); err != nil {
		return out, err
	}
	// Recorded, the bring has succeeded. A clean-up that fails here is not its
	// failure: a sweep removes what is left.
	if fmf, err = ReadManifest(fromDir); err == nil {
		m.endDerived(context.WithoutCancel(ctx), from, fromDir, fmf, endBrought)
	}
	return out, nil
}

// broughtText says that the work of mf was brought, where and when.
func broughtText(mf Manifest) string {
	return fmt.Sprintf("its work was brought into place %s as %q on %s", mf.BroughtInto, mf.BroughtAs, mf.BroughtAt.Format(time.RFC3339))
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
		dest := broughtPrefix + as + "/" + bringName(strings.TrimPrefix(ref, heldPrefix))
		// A name the return of the place brought into would not carry is refused
		// here, before anything is written.
		if !validRef(dest) {
			return bringRepo{}, fmt.Errorf("checkout: the work held for %s would be the branch %q, a name a return does not carry", h.Path, dest)
		}
		br.refspec = append(br.refspec, ref+":"+dest)
		br.refs = append(br.refs, agentworkspace.BroughtRef{Name: dest, OID: oid})
	}
	if len(br.refs) == 0 {
		return bringRepo{}, fmt.Errorf("checkout: nothing to bring for %s", h.Path)
	}
	return br, nil
}

// bringName is the name a held head takes under brought/<as>/: a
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
	stdout, stderr, exit, xerr := ex.Exec(fctx, argv, nil, "", nil)
	if terr := timedOut(ctx, fctx, "the fetch into "+br.path, bringTimeout); terr != nil {
		return terr
	}
	if xerr != nil {
		return fmt.Errorf("checkout: bring into %s: %w", br.path, xerr)
	}
	if exit != 0 {
		return fmt.Errorf("checkout: bring into %s: the fetch exited %d: %s", br.path, exit, lastLine(string(stderr)))
	}
	// The held work goes only when the place has each branch at its commit.
	have := strings.Fields(string(stdout))
	for i, r := range br.refs {
		if i >= len(have) || have[i] != r.OID {
			return fmt.Errorf("checkout: bring into %s: %s is not at %s after the fetch", br.path, r.Name, r.OID)
		}
	}
	return nil
}
