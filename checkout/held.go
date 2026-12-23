package checkout

// Landing held work: the heads a returned derived place holds, landed in the
// person's repository as a plain place's return lands its bundle. The design is
// docs/peer-place.md.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// LandHeld lands the work the returned derived place id holds in the person's
// repository. See HeldLander. Each repository lands by Land, on
// workspace/<id>/<branch>, with the checks, review items and refusals of a return,
// and host git alone. The branch holds the snapshot commit the place began from,
// since the work is on top of it, and Commits counts it. Once every repository is
// landed, every held head of it, the place is over, with a tombstone that says
// "landed"; a repository a return refused keeps its bundle, and the place's directory
// with it. A landing that fails keeps all the held work and returns the partial result
// with an error; a later call does not land again what landed, nor try again what was
// refused for good.
func (m *DockerMaker) LandHeld(ctx context.Context, id string) (agentworkspace.Returned, error) {
	if !placeIDPattern.MatchString(id) {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	defer release()
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	lock, err := LockDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return agentworkspace.Returned{}, m.goneError(id, fmt.Errorf("%w: place %s does not exist: %w", agentworkspace.ErrPlaceGone, id, err))
	case errors.Is(err, ErrLocked):
		mf, rerr := ReadManifest(dir)
		if rerr != nil {
			return agentworkspace.Returned{}, errors.Join(err, rerr)
		}
		if mf.DerivedFrom == "" {
			return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is not a derived place", id)
		}
		state, _ := childState(mf)
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is %s and is locked by a holder or another call, so nothing is landed: %w", id, state, err)
	case err != nil:
		return agentworkspace.Returned{}, err
	}
	defer lock.Unlock()
	mf, err := ReadManifest(dir)
	if err != nil {
		return agentworkspace.Returned{}, m.goneError(id, err)
	}
	if mf.DerivedFrom == "" {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is not a derived place", id)
	}
	switch st, _ := childState(mf); {
	case st == agentworkspace.StateGone:
		if terr := m.tombstoneError(id); terr != nil {
			return agentworkspace.Returned{}, terr
		}
		return agentworkspace.Returned{}, fmt.Errorf("%w: place %s is gone and holds no work", agentworkspace.ErrPlaceGone, id)
	case st != agentworkspace.StateHeld && st != agentworkspace.StateBrought:
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is %s: only held work is landed", id, st)
	case mf.Freed:
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is %s and its files were freed, so there is nothing to land", id, st)
	}
	return m.landHeld(ctx, id, dir, mf)
}

// landHeld is LandHeld's work on the place id, which holds work: the caller holds
// its turn and its directory's lock.
func (m *DockerMaker) landHeld(ctx context.Context, id, dir string, mf Manifest) (agentworkspace.Returned, error) {
	var out agentworkspace.Returned
	var again, never []string // the repositories that did not land
	for i := range mf.Repos {
		mr := mf.Repos[i]
		rr := agentworkspace.ReturnedRepo{Path: relTo(mf.Location, mr.Path)}
		switch {
		case len(mr.Returned) == 0:
			// Nothing held: what the return said of it, a kept bundle included.
			rr.Err, rr.Bundle = mr.Err, mr.Bundle
		case mr.LandedHead == "" && mr.LandErr != "":
			rr.Err, rr.Held = mr.LandErr, true
			never = append(never, rr.Path)
		case mr.LandedHead == "":
			landed, err := m.landRepo(ctx, id, dir, mr, i)
			if err != nil {
				landed.Repo.Err, landed.Repo.Retryable = err.Error(), true
			} else if head := missingHead(mr.Returned, landed.Refs); head != "" && landed.Repo.Err == "" {
				landed.Repo.Err = fmt.Sprintf("checkout: the held head %s did not land", head)
			}
			out.Notes = append(out.Notes, landed.Notes...)
			if landed.Repo.Err != "" {
				// A head that landed before another was refused is in the person's
				// repository, so what is to be reviewed of it is said.
				out.Review = append(out.Review, locationReview(mf.Location, mr.Path, landed.Review)...)
				rr.Err, rr.Retryable, rr.Held = landed.Repo.Err, landed.Repo.Retryable, true
				if rr.Retryable {
					again = append(again, rr.Path)
					break
				}
				never = append(never, rr.Path)
				// Never cleared: nothing changes the held work after the return, so
				// what refused it for good would refuse it again. Heads of this
				// repository that did land stay in the person's repository: each
				// passed the landing's checks, removing a branch there could take
				// what the person has since built on it, and the place still holds
				// all the work.
				if err := recordRepo(dir, &mf, i, func(r *ManifestRepo) { r.LandErr = rr.Err }); err != nil {
					return out, fmt.Errorf("checkout: land %s: %w", id, err)
				}
				break
			}
			if err := recordRepo(dir, &mf, i, func(r *ManifestRepo) {
				r.LandedBranch, r.LandedHead, r.LandedCommits = landed.Repo.Branch, landed.Repo.Head, landed.Repo.Commits
				r.LandedReview = locationReview(mf.Location, r.Path, landed.Review)
				r.LandedRefs = landed.Refs
			}); err != nil {
				return out, fmt.Errorf("checkout: land %s: %w", id, err)
			}
			mr = mf.Repos[i]
		}
		rr.Branch, rr.Head, rr.Commits = mr.LandedBranch, mr.LandedHead, mr.LandedCommits
		if rr.Head == "" {
			rr.Head = mr.StartHead
		} else {
			rr.Tree = m.hostTree(ctx, mr.Path, mr.LandedHead)
			for _, lr := range mr.LandedRefs {
				if lr.Branch != mr.LandedBranch {
					rr.Unnamed = append(rr.Unnamed, "refs/heads/"+lr.Branch)
				}
			}
		}
		out.Review = append(out.Review, mr.LandedReview...)
		out.Repos = append(out.Repos, rr)
	}
	var unfinished []string
	if len(again) > 0 {
		unfinished = append(unfinished, strings.Join(again, ", ")+" can be landed again")
	}
	if len(never) > 0 {
		unfinished = append(unfinished, strings.Join(never, ", ")+" cannot be landed")
	}
	if len(unfinished) > 0 {
		return out, fmt.Errorf("checkout: land %s is not finished: %s", id, strings.Join(unfinished, ", and "))
	}

	// Every repository landed: the place is over.
	kept, err := m.endDerived(ctx, id, dir, mf, endLanded)
	if err != nil {
		return out, fmt.Errorf("checkout: land %s: %w", id, err)
	}
	out.Notes = append(out.Notes, kept...)
	return out, nil
}

// endDerived ends the returned derived place id: its held work was landed, brought
// long ago or dropped, or it held none. It unpins, writes the tombstone of kind and
// only then removes the directory, so another process finds the one or the other. A
// repository a return refused keeps its bundle or clone, and so the directory and the
// pins stay for it, holding nothing, and it returns a note for each that is kept. The
// caller holds the directory's lock.
func (m *DockerMaker) endDerived(ctx context.Context, id, dir string, mf Manifest, kind string) ([]string, error) {
	refused := slices.ContainsFunc(mf.Repos, func(mr ManifestRepo) bool { return !isClean(mr) })
	if !refused {
		if err := unpinPlace(context.WithoutCancel(ctx), m.o.Git, id, mf); err != nil {
			return nil, err
		}
	}
	m.writeTombstone(tombstone{ID: id, Parent: mf.DerivedFrom, Kind: kind})
	if !refused {
		return nil, removeTree(dir)
	}
	if err := removeTree(filepath.Join(dir, returnedDir)); err != nil {
		return nil, err
	}
	return keptNotes(mf), UpdateManifest(dir, func(d *Manifest) {
		d.Ended, d.Brought, d.BroughtRefs, d.HeldSince = true, false, nil, time.Time{}
		for i := range d.Repos {
			d.Repos[i].Returned = nil
		}
	})
}

// keptNotes names each bundle and clone the derived place mf still has of a
// repository whose work did not return.
func keptNotes(mf Manifest) []string {
	var notes []string
	for _, mr := range mf.Repos {
		if isClean(mr) {
			continue
		}
		for _, p := range []string{mr.Bundle, mr.Clone} {
			if _, err := os.Lstat(p); p != "" && err == nil {
				notes = append(notes, fmt.Sprintf("checkout: the work of %s that did not return is kept at %s", relTo(mf.Location, mr.Path), p))
			}
		}
	}
	return notes
}

// bundleRef is the name a bundle gives the held head h, as Land takes it: the held
// refs are refs/returned/<name>, and Land takes refs/<name>.
func bundleRef(h HeldHead) string {
	name := strings.TrimPrefix(h.Ref, heldPrefix)
	if name == "HEAD" {
		return name
	}
	return "refs/" + name
}

// missingHead is the first of the held heads that is not among the landed ones, by
// its name in the returned repository, or "".
func missingHead(held []HeldHead, landed []LandedRef) string {
	for _, h := range held {
		ref := bundleRef(h)
		if !slices.ContainsFunc(landed, func(l LandedRef) bool { return l.Name == ref && l.New == h.OID }) {
			return strings.TrimPrefix(h.Ref, heldPrefix)
		}
	}
	return ""
}

// refusedForGood names each repository whose held work a landing refused for good,
// with why, when no other held work is left to land; else "".
func refusedForGood(mf Manifest) string {
	var out []string
	for _, mr := range mf.Repos {
		if len(mr.Returned) == 0 || mr.LandedHead != "" {
			continue
		}
		if mr.LandErr == "" {
			return ""
		}
		out = append(out, fmt.Sprintf("%s (%s)", relTo(mf.Location, mr.Path), mr.LandErr))
	}
	return strings.Join(out, "; ")
}

// landRepo lands the heads the derived place id holds for its repository mr. The
// held refs are not the names Land takes (bundleRef), so a repository over the held
// one, made and removed here, names them so and the bundle is made there, past the
// start head. It holds everything the person's repository
// may lack, the snapshot commit included.
func (m *DockerMaker) landRepo(ctx context.Context, id, dir string, mr ManifestRepo, i int) (_ Landed, err error) {
	scratch := filepath.Join(dir, scratchDir, repoName(mr, i))
	if err := removeTree(scratch); err != nil {
		return Landed{}, err
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return Landed{}, fmt.Errorf("checkout: scratch directory: %w", err)
	}
	defer func() { err = errors.Join(err, removeTree(filepath.Join(dir, scratchDir))) }()
	g := m.o.Git
	q := filepath.Join(scratch, "held.git")
	if _, err := g.Run(ctx, scratch, "init", "--bare", "--quiet", "--template=", q); err != nil {
		return Landed{}, err
	}
	held := filepath.Join(dir, returnedDir, filepath.Base(mr.Clone)+".git", "objects")
	if err := writeAltFile(filepath.Join(q, "objects", "info", "alternates"), []string{held}); err != nil {
		return Landed{}, err
	}
	var refs []string
	for _, h := range mr.Returned {
		ref := bundleRef(h)
		if _, err := g.Run(ctx, q, "update-ref", "--no-deref", ref, h.OID); err != nil {
			return Landed{}, fmt.Errorf("checkout: the work held for %s: %w", mr.Path, err)
		}
		refs = append(refs, ref)
	}
	bundle := filepath.Join(scratch, "held.bundle")
	args := append([]string{"bundle", "create", bundle}, refs...)
	if _, err := g.Run(ctx, q, append(slices.Clone(args), "--not", mr.StartHead)...); err != nil {
		// A start head that is not there to be seen: a full bundle.
		if _, err2 := g.Run(ctx, q, args...); err2 != nil {
			return Landed{}, fmt.Errorf("checkout: bundle the work held for %s: %w", mr.Path, errors.Join(err, err2))
		}
	}
	return Land(ctx, g, LandRequest{
		Repo:      mr.Path,
		Bundle:    bundle,
		ID:        id,
		StartHead: mr.StartHead,
		// The place's own branch is the head the result reports.
		StartBranch: "refs/heads/" + derivedBranch,
		StartRefs:   mr.StartRefs,
		Scratch:     scratch,
	})
}
