package checkout

// The return and the abandon of a place made in rw mode. The place's git
// directories are the person's repositories' own, built on the host
// (rwgit.go), so its pack runs over the person's paths and its bundles carry
// the work back as clone mode's do. What differs is the landing: the work is in
// the person's tree already, so each git entry the session made is disabled,
// the person's HEAD moves to the work only when that is safe, and nothing is
// recovered from a place whose container cannot be stopped. The design is
// docs/checkout.md, "rw mode".

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// rwDisabledTag is what a disabled git entry is renamed with, followed by the
// place's id.
const rwDisabledTag = ".agentworkspace-disabled-"

// rwGitStates are the entries of a git directory that say a merge, a
// cherry-pick, a revert or a rebase is in progress.
var rwGitStates = []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"}

// rwNotRecovered is the error of an rw place whose container cannot be stopped,
// or is gone, while its pack is not done. Nothing is recovered from it yet, and
// everything is kept: its work is in its git directories.
func rwNotRecovered(dir string, cause error) error {
	err := fmt.Errorf("checkout: an rw place whose container cannot be stopped is not recovered yet; its work is in %s; Abandon ends it and keeps that work", filepath.Join(dir, rwGitDirsDir))
	if cause != nil {
		return fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// rwUnpacked is the error of an rw place whose work is not packed, from its pack
// step: the container is stopped or gone with nothing to stop, or a pack failed.
// A return fails on it and keeps everything; an abandon ends the place without
// recovering anything (rwAbandonUnpacked).
type rwUnpacked struct {
	err error
}

func (u rwUnpacked) Error() string { return u.err.Error() }

func (u rwUnpacked) Unwrap() error { return u.err }

// rwCollect is step A of an rw return or abandon: the place's processes are
// killed and its work is packed, as clone mode packs it. The commit and the
// bundles run over the person's paths, which are the place's own git
// directories. A place whose container runs is killed and packed; a place whose
// container is gone has nothing run, so that is an error unless its pack is done
// already. A kill that fails is returned as killErr, not as err: the processes
// may still run, so a return fails on it (retryably) and an abandon removes the
// container instead. A pack step's error is err, and the container keeps running
// for the next call to kill and pack again.
func (m *DockerMaker) rwCollect(ctx context.Context, dir string, lp *livePlace, mf *Manifest) (error, error) {
	if err := m.beginReturn(dir, mf); err != nil {
		return nil, err
	}
	if !lp.noContainer() {
		running, err := m.containerRunning(ctx, lp.c.ID())
		if err != nil {
			return nil, err
		}
		if running {
			if err := m.kill(ctx, lp, mf.SleepPID); err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				return err, nil
			}
			if err := m.packRepos(ctx, lp, dir, mf); err != nil {
				return nil, rwUnpacked{err}
			}
			return nil, nil
		}
	}
	if packed(mf) {
		return nil, nil
	}
	return nil, rwUnpacked{rwNotRecovered(dir, nil)}
}

// rwCloseContainer ends the container of lp, unless this maker ended it already.
// It runs once the pack is done, so a return tried again needs no container.
func rwCloseContainer(ctx context.Context, lp *livePlace) error {
	if lp.c == nil || lp.ended {
		return nil
	}
	if err := lp.c.Close(ctx); err != nil {
		return fmt.Errorf("end the container: %w", err)
	}
	lp.ended = true
	return nil
}

// rwEndContainer ends the place's container once its pack is done. A container
// held is closed by container.Close: docker rm -f -v, then its egress sidecar and
// network. A place found stopped or gone with its work packed holds none, and its
// container is removed by name, as Sweep's rerun removes a stopped one: the
// endpoint is checked first, since a container docker does not hold is gone only
// on this machine, and container.Remove then removes the container and its egress.
func (m *DockerMaker) rwEndContainer(ctx context.Context, lp *livePlace, mf Manifest) error {
	cctx := context.WithoutCancel(ctx)
	if lp.c != nil || lp.ended || mf.ContainerName == "" {
		return rwCloseContainer(cctx, lp)
	}
	if err := m.checkEndpoint(cctx); err != nil {
		return err
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	if err := container.Remove(cctx, mf.ContainerName, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)); err != nil {
		return fmt.Errorf("remove the stopped container: %w", err)
	}
	if err := m.removeServicesOf(cctx, mf.ID, mf); err != nil {
		return fmt.Errorf("remove the services: %w", err)
	}
	lp.ended = true
	return nil
}

// rwPending names the repositories whose pack failed retryably, for a return
// that cannot land because its pack is not done.
func rwPending(mf Manifest) string {
	var why []string
	for _, mr := range mf.Repos {
		if mr.Err != "" && mr.Retryable {
			why = append(why, mr.Path+": "+mr.Err)
		}
	}
	if len(why) == 0 {
		return "a repository's pack is not done"
	}
	return strings.Join(why, "; ")
}

// keptGitDirs are the place's git directories a return or abandon keeps: the git
// directory and the owner's git directory of each repository keep selects, each
// as a path under dir, once, in manifest order.
func keptGitDirs(dir string, mf Manifest, keep func(ManifestRepo) bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, mr := range mf.Repos {
		if !keep(mr) {
			continue
		}
		for _, p := range []string{mr.GitDir, mr.GitOwner} {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, filepath.Join(dir, filepath.FromSlash(p)))
		}
	}
	return out
}

// rwGitDirNotes is one note per kept git directory, each naming it, with the
// warning that git must not be run in it: its config and hooks are the session's.
func rwGitDirNotes(id string, dirs []string) []string {
	notes := make([]string, 0, len(dirs))
	for _, d := range dirs {
		notes = append(notes, fmt.Sprintf("checkout: %s: the place's git directory %s is kept; do not run git with this directory: its config and hooks are written by the session", id, shellQuote(d)))
	}
	return notes
}

// rwPrepare is steps C and D. Before host git runs in any of the person's
// repositories, each git directory and .git file the plan recorded is checked
// to be the one it was (CheckIdentity). Then each git entry the session made is
// disabled. The disabling is renames only, so it runs even when the check
// refuses: a mismatch refuses the repositories, and nothing is landed or
// unpinned.
func (m *DockerMaker) rwPrepare(id, dir string, mf *Manifest) error {
	if mf.RW == nil {
		return fmt.Errorf("checkout: the rw place %s holds no plan to check its repositories against", id)
	}
	idErr := CheckIdentity(mf.Location, mf.RW.Identity)
	disErr := m.rwDisable(id, dir, mf)
	if idErr != nil {
		return fmt.Errorf("refused: the person's repositories changed since the place was made, so nothing is landed or unpinned: %w", errors.Join(idErr, disErr))
	}
	return disErr
}

// rwRefused reports each repository of a refused rw return or abandon with the
// refusal, and names its saved bundle.
func rwRefused(mf Manifest, err error) []agentworkspace.ReturnedRepo {
	repos := make([]agentworkspace.ReturnedRepo, len(mf.Repos))
	for i, mr := range mf.Repos {
		repos[i] = agentworkspace.ReturnedRepo{Path: relTo(mf.Location, mr.Path), Head: mr.StartHead, Err: err.Error(), Bundle: mr.Bundle}
	}
	return repos
}

// rwDisable disables each git entry of the person's tree that the plan did not
// record, since the session made it, with one rename, so host git and the next
// return do not read it as a repository (scanForDisable finds them, and walks
// every directory without a bound). A git directory has its HEAD renamed; a .git
// file, link or other entry has its own name renamed; a bare-looking directory has
// its HEAD renamed. Nothing is moved whole. A .git directory with no HEAD is not
// renamed, and a note says it is not disabled. A directory that cannot be read is
// a note, and so is a rename that fails, which names the repository git must not
// be run in; the rest is still disabled.
// Each disable is recorded in the manifest before its rename, so a crash leaves
// the record, and the note gives the mv that restores it; a rename that fails
// replaces that note. A return tried again says the notes again.
func (m *DockerMaker) rwDisable(id, dir string, mf *Manifest) error {
	recorded := recordedGitPaths(mf.RW.Identity)
	startBare := map[string]bool{}
	for _, p := range mf.StartBareLike {
		startBare[p] = true
	}
	tag := rwDisabledTag + id
	cands, notes := scanForDisable(mf.Location, recorded, tag, startBare)
	for _, n := range notes {
		mf.Disabled = appendNote(mf.Disabled, n)
	}
	for _, n := range startBareChanges(mf.Location, *mf) {
		mf.Disabled = appendNote(mf.Disabled, n)
	}
	// Every candidate's target name and its note are settled before the first
	// rename, so one manifest write records every intent.
	type intent struct {
		c   disableCandidate
		to  string // the name renamed to, relative to the root
		ok  string // the note that gives the mv restoring it
		err error  // why no rename is planned, when set
	}
	intents := make([]intent, 0, len(cands))
	for _, c := range cands {
		it := intent{c: c}
		from := filepath.Join(mf.Location, filepath.FromSlash(c.from))
		it.err = withDirUnlocked(mf.Location, filepath.Dir(from), func() error {
			var err error
			it.to, err = freeDisabledName(mf.Location, c.to)
			return err
		})
		if it.err == nil {
			it.ok = disableOK(c.entry, from, filepath.Join(mf.Location, filepath.FromSlash(it.to)))
			mf.Disabled = appendNote(mf.Disabled, it.ok)
		} else {
			mf.Disabled = appendNote(mf.Disabled, disableFailed(mf.Location, c, it.err))
		}
		intents = append(intents, it)
	}
	if err := saveDisabled(dir, mf); err != nil {
		return err
	}
	for i := range intents {
		it := &intents[i]
		if it.err != nil {
			continue
		}
		from := filepath.Join(mf.Location, filepath.FromSlash(it.c.from))
		var used string
		err := withDirUnlocked(mf.Location, filepath.Dir(from), func() error {
			var rerr error
			used, rerr = renameDisabled(mf.Location, from, it.c.to, it.to)
			return rerr
		})
		if err != nil {
			// The rename did not happen, so there is nothing to restore: the note
			// of the intent is replaced by the failure.
			mf.Disabled = slices.DeleteFunc(mf.Disabled, func(s string) bool { return s == it.ok })
			mf.Disabled = appendNote(mf.Disabled, disableFailed(mf.Location, it.c, err))
			continue
		}
		if used != it.to {
			// The planned name was taken at the rename, so the entry went to a
			// fresh random name: its note names that one.
			mf.Disabled = slices.DeleteFunc(mf.Disabled, func(s string) bool { return s == it.ok })
			it.to = used
			it.ok = disableOK(it.c.entry, from, filepath.Join(mf.Location, filepath.FromSlash(used)))
			mf.Disabled = appendNote(mf.Disabled, it.ok)
		}
	}
	return saveDisabled(dir, mf)
}

// saveDisabled writes the manifest's notes of disabled git entries to dir.
func saveDisabled(dir string, mf *Manifest) error {
	return UpdateManifest(dir, func(d *Manifest) { d.Disabled = slices.Clone(mf.Disabled) })
}

// rwRefresh is step F for one of the person's repositories, a linked worktree's
// included. What the place's HEAD of it names is read from the state directory as
// data (rwPlaceHead), never by git in the place's git directory, and the person's
// HEAD moves only to work the return landed:
//   - the start branch, when the place's HEAD names it and its landing is a
//     fast-forward of it, moves to the landed work itself and HEAD stays on it
//     (rwFastForward); the workspace branch the work landed on is removed.
//   - any other branch the place's HEAD names moves the person's HEAD to the
//     branch that branch landed on (workspace/<id>/<branch>). A branch that did not
//     land has no work to move to: HEAD stays, with a note unless it is the start
//     branch.
//   - a commit the place's HEAD is detached at moves a detached start's HEAD to
//     that commit, when a detached head of the bundle landed at it.
//
// The person's HEAD moves only when it still names the start, the index has no
// staged changes and no merge, cherry-pick, revert or rebase is in progress
// (rwMoveHead). Otherwise HEAD stays, and the note says why. Nothing else is
// picked: a first landed branch is not the work the place ended on.
func rwRefresh(ctx context.Context, g *Git, dir string, mr ManifestRepo) []string {
	if !mr.Landed || mr.Err != "" {
		return nil
	}
	ph, why := rwPlaceHead(dir, mr)
	if why != "" {
		return []string{fmt.Sprintf("checkout: %s: HEAD is left as it is, because %s", shellQuote(mr.Path), why)}
	}
	if ph.ref != "" {
		return rwRefreshBranch(ctx, g, mr, ph.ref)
	}
	return rwRefreshDetached(ctx, g, mr, ph.oid)
}

// placeHead is what the place's HEAD names: a branch's full ref, or else a commit.
type placeHead struct {
	ref, oid string
}

// maxPlaceHead is the size a place's HEAD file may have: a ref line or a full
// object id is far smaller.
const maxPlaceHead = 1024

// rwPlaceHead reads the place's HEAD of mr's repository, at mr.GitHead under the
// state directory dir, as plain data. The file must be a regular file holding
// exactly "ref: refs/heads/<name>" with a valid name, or exactly a full object
// id (40 or 64 lowercase hex digits), each followed by a newline. Anything else
// is why, and the HEAD is not refreshed: a link, another ref namespace, other
// text, a missing file, or no recorded path.
func rwPlaceHead(dir string, mr ManifestRepo) (placeHead, string) {
	if mr.GitHead == "" {
		return placeHead{}, "the place recorded no git directory for this repository"
	}
	file := filepath.Join(dir, filepath.FromSlash(mr.GitHead))
	fi, err := os.Lstat(file)
	if err != nil {
		return placeHead{}, "the place's HEAD cannot be read: " + err.Error()
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxPlaceHead {
		return placeHead{}, "the place's HEAD is not a plain file of a HEAD's size"
	}
	data, err := readPlaceFile(dir, mr.GitHead, maxPlaceHead)
	if err != nil {
		return placeHead{}, "the place's HEAD cannot be read: " + strconv.Quote(err.Error())
	}
	text, ok := strings.CutSuffix(string(data), "\n")
	if !ok {
		return placeHead{}, "the place's HEAD is not one line"
	}
	if name, ok := strings.CutPrefix(text, "ref: "); ok {
		if !strings.HasPrefix(name, "refs/heads/") || !validRef(name) {
			return placeHead{}, "the place's HEAD names a ref that is not a branch"
		}
		return placeHead{ref: name}, ""
	}
	if isFullOID(text) {
		return placeHead{oid: text}, ""
	}
	return placeHead{}, "the place's HEAD is neither a branch nor a commit"
}

// isFullOID is whether s is a full object id: 40 digits for SHA-1, 64 for
// SHA-256, lowercase hex.
func isFullOID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// rwRefreshBranch is rwRefresh for a place whose HEAD names the branch ref. When
// ref is the start branch and its landing fast-forwards it, the start branch moves
// to the landed work and HEAD stays on it (rwFastForward). Otherwise the person's
// HEAD moves to the branch ref landed on, when ref landed; a start branch that
// cannot fast-forward takes that move, with the reason added to its note.
func rwRefreshBranch(ctx context.Context, g *Git, mr ManifestRepo, ref string) []string {
	var landed *LandedRef
	for i := range mr.LandedRefs {
		if mr.LandedRefs[i].Name == ref {
			landed = &mr.LandedRefs[i]
		}
	}
	if landed == nil {
		if ref == mr.StartBranch {
			return nil // the start branch did not move: nothing to move to, and nothing to say
		}
		return []string{fmt.Sprintf("checkout: %s: HEAD is left as it is, because the place ended on %s with no new work", shellQuote(mr.Path), shellQuote(strings.TrimPrefix(ref, "refs/heads/")))}
	}
	if ref == mr.StartBranch {
		notes, why := rwFastForward(ctx, g, mr, *landed)
		if why == "" {
			return notes
		}
		notes = rwMoveHead(ctx, g, mr, "refs/heads/"+landed.Branch, "")
		if len(notes) == 1 {
			notes[0] += fmt.Sprintf("; %s, so the work is on %s", why, landed.Branch)
		}
		return notes
	}
	return rwMoveHead(ctx, g, mr, "refs/heads/"+landed.Branch, "")
}

// rwFastForward moves the person's start branch to the work the return landed on
// it, when that is a fast-forward and nothing blocks HEAD, and removes the
// workspace branch the work landed on. It moves only when HEAD still names the
// start branch, the branch still holds the start commit, the index has no staged
// changes, no merge, cherry-pick, revert or rebase is in progress, and the start
// commit is an ancestor of the landed one. The branch moves by compare-and-swap
// from the start commit, and the index is reset without refreshing its stat
// information, as rwMoveHead does. A branch already at the landed commit, as a
// return tried again finds it, is done, and says nothing.
//
// The result is the notes, when the branch moved or was already there. When it
// did not move, why is the reason and the caller moves HEAD to the workspace
// branch instead.
func rwFastForward(ctx context.Context, g *Git, mr ManifestRepo, lr LandedRef) (notes []string, why string) {
	short := strings.TrimPrefix(mr.StartBranch, "refs/heads/")
	cur, err := symbolicHead(ctx, g, mr.Path)
	if err != nil {
		return nil, "git could not read HEAD: " + strconv.Quote(err.Error())
	}
	if cur != mr.StartBranch {
		return nil, "HEAD moved since the place was made"
	}
	tip, err := gitText(ctx, g, mr.Path, "rev-parse", "--verify", "-q", mr.StartBranch)
	if err != nil {
		return nil, "git could not read " + short + ": " + strconv.Quote(err.Error())
	}
	if tip == lr.New {
		if err := rwDropLanded(ctx, g, mr, lr); err != nil {
			return []string{fmt.Sprintf("checkout: %s: %s is at the work the return landed, but the workspace branch %s was not removed: %s", shellQuote(mr.Path), short, lr.Branch, strconv.Quote(err.Error()))}, ""
		}
		return nil, ""
	}
	if tip != mr.StartHead {
		return nil, short + " moved since the place was made"
	}
	if w, err := rwBlocked(ctx, g, mr.Path); err != nil {
		return nil, "git could not check the index and the repository's state: " + strconv.Quote(err.Error())
	} else if w != "" {
		return nil, w
	}
	ff, err := isAncestor(ctx, g, mr.Path, mr.StartHead, lr.New)
	if err != nil {
		return nil, "git could not compare " + short + " with the work: " + strconv.Quote(err.Error())
	}
	if !ff {
		return nil, "the work is not a fast-forward of " + short
	}
	if _, err := g.Run(ctx, mr.Path, "update-ref", mr.StartBranch, lr.New, mr.StartHead); err != nil {
		return nil, "git could not move " + short + ": " + strconv.Quote(err.Error())
	}

	// The branch has moved, so from here the result is the notes, not a fallback.
	notes = []string{fmt.Sprintf("checkout: %s: %s moved to %s, the work the return landed (a fast-forward)", shellQuote(mr.Path), short, shortOID(lr.New))}
	if _, err := g.Run(ctx, mr.Path, "reset", "--no-refresh", "--quiet"); err != nil {
		notes = append(notes, fmt.Sprintf("checkout: %s: %s moved to the work the return landed, but its index was not reset: run in %s: git reset --no-refresh --quiet (%s)", shellQuote(mr.Path), short, shellQuote(mr.Path), strconv.Quote(err.Error())))
	}
	if err := rwDropLanded(ctx, g, mr, lr); err != nil {
		notes = append(notes, fmt.Sprintf("checkout: %s: %s moved, but the workspace branch %s was not removed: %s", shellQuote(mr.Path), short, lr.Branch, strconv.Quote(err.Error())))
	}
	return notes, ""
}

// rwDropLanded removes the workspace branch lr landed on. A branch that is absent
// is done. One that holds the landed commit is deleted; one at another commit is
// not the landed work, so it is kept, and that is an error.
func rwDropLanded(ctx context.Context, g *Git, mr ManifestRepo, lr LandedRef) error {
	ref := "refs/heads/" + lr.Branch
	out, err := g.Run(ctx, mr.Path, "rev-parse", "--verify", "-q", ref)
	if exitStatus(err) == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	if at := strings.TrimSpace(string(out)); at != lr.New {
		return fmt.Errorf("%s is at %s, not the landed commit", lr.Branch, shortOID(at))
	}
	_, err = g.Run(ctx, mr.Path, "update-ref", "-d", ref, lr.New)
	return err
}

// isAncestor is whether commit ancestor is an ancestor of descendant in repo, or
// an error when git could not say (its exit status is neither 0 nor 1).
func isAncestor(ctx context.Context, g *Git, repo, ancestor, descendant string) (bool, error) {
	_, err := g.Run(ctx, repo, "merge-base", "--is-ancestor", ancestor, descendant)
	switch {
	case err == nil:
		return true, nil
	case exitStatus(err) == 1:
		return false, nil
	default:
		return false, err
	}
}

// shortOID is the first twelve digits of a commit id, or the whole id when it is
// shorter.
func shortOID(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

// rwRefreshDetached is rwRefresh for a place whose HEAD is detached at commit. A
// detached start moves to it when a detached head of the bundle landed at it.
func rwRefreshDetached(ctx context.Context, g *Git, mr ManifestRepo, commit string) []string {
	if commit == mr.StartHead {
		return nil
	}
	if mr.StartBranch != "" {
		return []string{fmt.Sprintf("checkout: %s: HEAD is left as it is, because the place's HEAD is detached at %s and the start was on %s", shellQuote(mr.Path), shellQuote(commit), shellQuote(strings.TrimPrefix(mr.StartBranch, "refs/heads/")))}
	}
	for _, lr := range mr.LandedRefs {
		if (lr.Name == "HEAD" || strings.HasPrefix(lr.Name, "refs/workspace-detached/")) && lr.New == commit {
			return rwMoveHead(ctx, g, mr, "", commit)
		}
	}
	return []string{fmt.Sprintf("checkout: %s: HEAD is left as it is, because the place's HEAD is detached at %s, which did not land", shellQuote(mr.Path), shellQuote(commit))}
}

// rwMoveHead moves the person's HEAD in mr's repository to the branch target, or,
// when target is "", detaches it at commit. It moves only when HEAD still names
// the start (the branch, or the detached start commit), the index has no staged
// changes and no merge, cherry-pick, revert or rebase is in progress. The index is
// reset without refreshing its stat information, so no clean filter runs on the
// agent's files. Otherwise HEAD stays and the note gives the commands that move it.
func rwMoveHead(ctx context.Context, g *Git, mr ManifestRepo, target, commit string) []string {
	cmds := fmt.Sprintf("git update-ref --no-deref HEAD %s && git reset --no-refresh --quiet", commit)
	if target != "" {
		cmds = fmt.Sprintf("git symbolic-ref HEAD %s && git reset --no-refresh --quiet", target)
	}
	left := func(why string) []string {
		return []string{fmt.Sprintf("checkout: %s: HEAD is left as it is, because %s; to move it to the work the return landed, run in %s: %s", shellQuote(mr.Path), why, shellQuote(mr.Path), cmds)}
	}

	cur, err := symbolicHead(ctx, g, mr.Path)
	if err != nil {
		return left("git could not read HEAD: " + strconv.Quote(err.Error()))
	}
	head, err := gitText(ctx, g, mr.Path, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return left("git could not read HEAD's commit: " + strconv.Quote(err.Error()))
	}
	if (target != "" && cur == target) || (target == "" && cur == "" && head == commit) {
		return nil // already moved to the work it landed
	}
	if cur != mr.StartBranch || head != mr.StartHead {
		return left("HEAD moved since the place was made")
	}
	if why, err := rwBlocked(ctx, g, mr.Path); err != nil {
		return left("git could not check the index and the repository's state: " + strconv.Quote(err.Error()))
	} else if why != "" {
		return left(why)
	}

	if target != "" {
		if _, err := g.Run(ctx, mr.Path, "symbolic-ref", "HEAD", target); err != nil {
			return left("git could not move HEAD: " + strconv.Quote(err.Error()))
		}
	} else if _, err := g.Run(ctx, mr.Path, "update-ref", "--no-deref", "HEAD", commit); err != nil {
		return left("git could not move HEAD: " + strconv.Quote(err.Error()))
	}
	if _, err := g.Run(ctx, mr.Path, "reset", "--no-refresh", "--quiet"); err != nil {
		return []string{fmt.Sprintf("checkout: %s: HEAD moved to the work the return landed, but its index was not reset: run in %s: git reset --no-refresh --quiet (%s)", shellQuote(mr.Path), shellQuote(mr.Path), strconv.Quote(err.Error()))}
	}
	if target == "" {
		return []string{fmt.Sprintf("checkout: %s: HEAD now names commit %s, where the return landed the work", shellQuote(mr.Path), shellQuote(commit))}
	}
	note := fmt.Sprintf("checkout: %s: HEAD now names %s, where the return landed the work", shellQuote(mr.Path), shellQuote(strings.TrimPrefix(target, "refs/heads/")))
	if mr.StartBranch != "" {
		note += fmt.Sprintf("; %s is unchanged", shellQuote(strings.TrimPrefix(mr.StartBranch, "refs/heads/")))
	}
	return []string{note}
}

// rwBlocked is why HEAD must not move in the repository at repo, or "" when
// nothing blocks it: the index has staged changes (submodule changes included,
// even where .gitmodules says to ignore them), or a merge, cherry-pick, revert or
// rebase is in progress in its git directory.
func rwBlocked(ctx context.Context, g *Git, repo string) (string, error) {
	if _, err := g.Run(ctx, repo, "diff", "--cached", "--quiet", "--ignore-submodules=none"); err != nil {
		if exitStatus(err) != 1 {
			return "", err
		}
		return "the index has staged changes", nil
	}
	gd, err := gitText(ctx, g, repo, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	for _, name := range rwGitStates {
		if _, err := os.Lstat(filepath.Join(gd, name)); err == nil {
			return "a merge, cherry-pick, revert or rebase is in progress (" + name + ")", nil
		}
	}
	return "", nil
}

// symbolicHead is the full name of the branch HEAD names in repo, or "" when HEAD
// is detached.
func symbolicHead(ctx context.Context, g *Git, repo string) (string, error) {
	out, err := g.Run(ctx, repo, "symbolic-ref", "-q", "HEAD")
	if exitStatus(err) == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// exitStatus is the status git exited with, or -1 when err is not a git exit.
func exitStatus(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// rwReturnPlace is Return's work on the rw place id, which the maker holds as lp
// with the manifest mf: the pack (step A), the container ended once the pack is
// done (B), the checks and the disabling (C, D), the landings and the HEAD
// refreshes (E, F), and the end (G). It is held until it ends, as clone mode's
// return is, and a return tried again runs from its first step.
func (m *DockerMaker) rwReturnPlace(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) (agentworkspace.Returned, error) {
	killErr, err := m.rwCollect(ctx, dir, lp, &mf)
	if killErr != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: return %s: %w", id, rwNotRecovered(dir, killErr))
	}
	if err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	// A pack that a repository's retryable failure left unfinished does no host
	// work: nothing is disabled, landed or moved, and the container keeps running.
	if !packed(&mf) {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: return %s: the pack is not done (%s), so nothing is landed and the place's container keeps running; a return tried again packs again", id, rwPending(mf))
	}
	// The pack is done, so the container ends before any host work.
	if err := m.rwEndContainer(ctx, lp, mf); err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	if err := m.rwPrepare(id, dir, &mf); err != nil {
		notes := append(slices.Clone(mf.Disabled), rwGitDirNotes(id, keptGitDirs(dir, mf, func(ManifestRepo) bool { return true }))...)
		return agentworkspace.Returned{Repos: rwRefused(mf, err), Notes: notes}, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	out, err := m.finishReturn(ctx, id, dir, mf, lp, agentworkspace.Returned{Notes: slices.Clone(mf.Disabled)})
	if err != nil {
		return out, err
	}
	m.forget(id)
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	return out, nil
}

// rwEnd is step G of an rw return whose landings are all done, with no repository
// left to retry. The container goes first. A clean repository is unpinned and its
// saved bundle removed; the others keep their bundles and pins. When every
// repository is clean the state directory goes, git directories included.
// Otherwise it stays with its manifest, marked ended. Of the git entries, only
// those of the repositories that are kept stay (rwPruneGitDirs), and each kept
// git directory is named in a note.
func (m *DockerMaker) rwEnd(ctx context.Context, id, dir string, lp *livePlace, mf Manifest, out agentworkspace.Returned) (agentworkspace.Returned, error) {
	cctx := context.WithoutCancel(ctx)
	if err := rwCloseContainer(cctx, lp); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	out.Notes = append(out.Notes, rwGitDirNotes(id, keptGitDirs(dir, mf, keepsClone))...)
	var errs []error
	if err := removeCaches(cctx, m.o.Docker, dir, &mf); err != nil {
		errs = append(errs, err)
	}
	kept := false
	for _, mr := range mf.Repos {
		if !isClean(mr) {
			kept = true
			continue
		}
		if err := Unpin(cctx, m.o.Git, mr.Path, id); err != nil {
			errs = append(errs, err)
		}
		if mr.Bundle != "" {
			errs = append(errs, removeTree(mr.Bundle))
		}
	}
	errs = append(errs, removeTree(filepath.Join(dir, scratchDir)), rwPruneGitDirs(dir, mf))
	// The bundles directory goes only when every bundle in it was removed.
	os.Remove(filepath.Join(dir, bundlesDir))
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	if !kept {
		if err := removeTree(dir); err != nil {
			return out, fmt.Errorf("checkout: return %s: %w", id, err)
		}
		return out, nil
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.Ended = true }); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	return out, nil
}

// rwStashNotes is the note a return gives a repository whose stashes landed: the
// command that applies the newest, stash/0, and where the older ones are. A
// repository with no stash, or whose stash/0 did not land (its Err says why), gets
// none.
func rwStashNotes(id string, mr ManifestRepo) []string {
	n := stashCount(mr)
	// top is the branch stash/0 landed on, as the landing named it (it has the
	// workspace/<id>/ prefix, and another name when that one was taken); the older
	// stashes are the numbers after it.
	top := ""
	for _, lr := range mr.LandedRefs {
		if lr.Name == stashRefPrefix+"0" {
			top = lr.Branch
		}
	}
	if n == 0 || top == "" {
		return nil
	}
	q := shellQuote(mr.Path)
	note := fmt.Sprintf("checkout: the place stashed changes in %s; apply with: git -C %s stash apply %s", q, q, shellQuote(top))
	if n > 1 {
		base := strings.TrimSuffix(top, "0")
		note += fmt.Sprintf("; the older stashes are %s1 to %s%d, newest first", base, base, n-1)
	}
	return []string{note}
}

// rwLeftNotes is the note a return gives an rw repository whose commit step left
// its worktree with changes (Committed "left"): the changes are in the person's
// tree, not committed, and they stay there. Any other repository gets none.
func rwLeftNotes(mr ManifestRepo) []string {
	if mr.Committed != "left" {
		return nil
	}
	return []string{fmt.Sprintf("checkout: uncommitted changes are left in %s, as the session left them", shellQuote(mr.Path))}
}

// rwReportHead is where a return's report says repository mr's HEAD is, when the
// person's HEAD moved to work the return landed: the branch it moved to and the
// commit it names, or, for a detached HEAD that landed, the commit alone. When the
// start branch fast-forwarded to its landing (rwFastForward), HEAD names the start
// branch at the landed commit, which is what is reported. When it did not move,
// the start branch's landing is named if it landed. ok is false otherwise, and the
// report keeps what landed.
func rwReportHead(ctx context.Context, g *Git, mr ManifestRepo) (branch, head string, ok bool) {
	if !mr.Landed || mr.Err != "" {
		return "", "", false
	}
	cur, err := symbolicHead(ctx, g, mr.Path)
	if err != nil {
		return "", "", false
	}
	if cur != "" {
		for _, lr := range mr.LandedRefs {
			if "refs/heads/"+lr.Branch == cur {
				return lr.Branch, lr.New, true
			}
		}
		if cur == mr.StartBranch {
			at, err := gitText(ctx, g, mr.Path, "rev-parse", "--verify", "-q", "HEAD")
			for _, lr := range mr.LandedRefs {
				if err == nil && lr.Name == mr.StartBranch && lr.New == at {
					return strings.TrimPrefix(cur, "refs/heads/"), at, true
				}
			}
		}
	} else if head, err := gitText(ctx, g, mr.Path, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		for _, lr := range mr.LandedRefs {
			if (lr.Name == "HEAD" || strings.HasPrefix(lr.Name, "refs/workspace-detached/")) && lr.New == head {
				return "", head, true
			}
		}
	}
	if mr.StartBranch != "" {
		for _, lr := range mr.LandedRefs {
			if lr.Name == mr.StartBranch {
				return lr.Branch, lr.New, true
			}
		}
	}
	return "", "", false
}

// rwStashAbandonNote is the note an abandon gives a repository with stashes: the
// stashes are in its place git directory, which is kept, and in the bundle when
// one was saved, with the command that fetches them into the person's repository.
// Without a bundle the directory's config is the agent's, so only the objects can
// be copied out, with care.
func rwStashAbandonNote(id, dir string, mr ManifestRepo) string {
	q := shellQuote(mr.Path)
	gd := shellQuote(filepath.Join(dir, filepath.FromSlash(stashKey(mr))))
	if mr.Bundle != "" {
		b := shellQuote(mr.Bundle)
		return fmt.Sprintf("checkout: abandon %s: the place stashed the person's uncommitted changes in %s, and they are not landed; the stashes are in the bundle %s and in the kept git directory %s; to fetch them, run: git -c fetch.fsckObjects=true -C %s fetch %s %s", id, q, b, gd, q, b, shellQuote("refs/agentworkspace-stash/*:refs/heads/recovered-stash/*"))
	}
	return fmt.Sprintf("checkout: abandon %s: the place stashed the person's uncommitted changes in %s, and no bundle of them was saved; the stashes are in the kept git directory %s, whose config is agent-written: copy the objects out with care, and do not run git in it", id, q, gd)
}

// stashKey is the place git directory a repository's refs/stash is in: its own
// git directory; a submodule's own, its modules/<name> under its owner's git
// directory, which is the directory of its GitHead; or for a linked worktree, its
// owner's (GitOwner), which shares refs/stash. "" when it has none.
func stashKey(mr ManifestRepo) string {
	if mr.GitDir != "" {
		return mr.GitDir
	}
	if mod := path.Dir(mr.GitHead); mr.GitHead != "" && strings.Contains(mod, "/modules/") {
		return mod
	}
	return mr.GitOwner
}

// stashOwned is whether repository i of an rw place owns the stashes of its place
// git directory: it packs them and lands them. Linked worktrees share one
// refs/stash per git directory, so one repository owns it, the main worktree
// (whose own git directory it is) or else the first that names it, and read-only
// repositories never do. A repository with no git directory owns its own stashes.
func stashOwned(repos []ManifestRepo, i int) bool {
	key := stashKey(repos[i])
	if key == "" {
		return true
	}
	owner := -1
	for j, mr := range repos {
		if mr.ReadOnly || stashKey(mr) != key {
			continue
		}
		if mr.GitDir == key {
			owner = j
			break
		}
		if owner < 0 {
			owner = j
		}
	}
	return owner == i
}

// withoutStashRefs is current without the temporary stash refs (stashRefPrefix).
func withoutStashRefs(current map[string]string) map[string]string {
	out := make(map[string]string, len(current))
	for name, oid := range current {
		if !strings.HasPrefix(name, stashRefPrefix) {
			out[name] = oid
		}
	}
	return out
}

// rwCountStashes counts the stashes of each rw repository that no pack counted
// (its Stashes unset), as data: the stash reflog's lines in its place git
// directory. The counts are recorded in the manifest, so a later call does not
// count them again. A count that fails is unknown, not zero: the repository is
// marked StashUnknown in memory, which keeps its git directory as if it had
// stashes, and the note returned says so. It is not recorded, so a later call
// counts again. The error is only for a count that cannot be recorded.
func rwCountStashes(dir string, mf *Manifest) ([]string, error) {
	if mf.Mode != rwModeName {
		return nil, nil
	}
	var notes []string
	for i, mr := range mf.Repos {
		key := stashKey(mr)
		if mr.ReadOnly || mr.Stashes != nil || key == "" || !stashOwned(mf.Repos, i) {
			continue
		}
		n, err := stashesOnDisk(dir, key)
		if err != nil {
			mf.Repos[i].StashUnknown = true
			notes = append(notes, fmt.Sprintf("checkout: could not count the stashes of %s: %s; its place git directory is kept", shellQuote(mr.Path), strconv.Quote(err.Error())))
			continue
		}
		if err := recordRepo(dir, mf, i, func(r *ManifestRepo) { r.Stashes = &n }); err != nil {
			return notes, err
		}
	}
	return notes, nil
}

// stashesOnDisk counts the stashes of the place git directory key, a path below
// the place's dir that is gitdirs/<n> or a submodule's gitdirs/<n>/modules/<name>,
// without running git: the non-empty lines of its refs/stash reflog, or 1 when
// refs/stash names a stash and the reflog holds none, loose or in packed-refs. The
// reads are rooted at gitdirs/<n>, the place git directory's root, so a link the
// session planted under it, which leaves that root, is refused by the root and is
// never followed.
func stashesOnDisk(dir, key string) (int, error) {
	parts := strings.SplitN(filepath.ToSlash(key), "/", 3)
	if len(parts) < 2 || parts[0] != rwGitDirsDir {
		return 0, fmt.Errorf("checkout: the stash directory %q is not under %s", key, rwGitDirsDir)
	}
	root := filepath.Join(dir, rwGitDirsDir, parts[1])
	prefix := ""
	if len(parts) == 3 {
		prefix = parts[2] + "/"
	}
	gitDir := filepath.Join(dir, filepath.FromSlash(key))
	data, err := readPlaceFile(root, prefix+"logs/refs/stash", maxPlaceFile)
	if err != nil && !isAbsent(err) {
		return 0, fmt.Errorf("checkout: read the stash reflog of %s: %w", gitDir, err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	if n > 0 {
		return n, nil
	}
	// refs/stash is only looked at, never read: its name is enough.
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return 0, fmt.Errorf("checkout: read the stash of %s: %w", gitDir, err)
	}
	defer rootFS.Close()
	if _, err := rootFS.Lstat(prefix + "refs/stash"); err == nil {
		return 1, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("checkout: read the stash of %s: %w", gitDir, err)
	}
	packed, err := readPlaceFile(root, prefix+"packed-refs", maxPackedRefs)
	if isAbsent(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("checkout: read the packed refs of %s: %w", gitDir, err)
	}
	for _, line := range strings.Split(string(packed), "\n") {
		if strings.HasSuffix(line, " refs/stash") {
			return 1, nil
		}
	}
	return 0, nil
}

// rwPruneGitDirs removes the place's git entries that no kept repository needs.
// A repository keeps (keepsClone) its own git directory and generated .git file,
// and the git directory its .git file names, which is another repository's when it
// is a linked worktree's or a submodule's. Every other repository's entries are
// removed; the gitdirs and gitfiles directories go when they are empty.
func rwPruneGitDirs(dir string, mf Manifest) error {
	keep := map[string]bool{}
	for _, mr := range mf.Repos {
		if !keepsClone(mr) {
			continue
		}
		for _, p := range []string{mr.GitDir, mr.GitFile, mr.GitOwner} {
			if p != "" {
				keep[p] = true
			}
		}
	}
	var errs []error
	seen := map[string]bool{}
	for _, mr := range mf.Repos {
		for _, p := range []string{mr.GitDir, mr.GitFile} {
			if p == "" || keep[p] || seen[p] {
				continue
			}
			seen[p] = true
			errs = append(errs, removeTree(filepath.Join(dir, filepath.FromSlash(p))))
		}
	}
	for _, d := range []string{rwGitFilesDir, rwGitDirsDir} {
		os.Remove(filepath.Join(dir, d)) // goes only when empty
	}
	return errors.Join(errs...)
}

// rwAbandonRefused ends an abandon whose repositories changed since the place was
// made. Nothing is unpinned, removed or pruned: the pins, the bundles and the
// place's git directories all stay, and the place is marked abandoned and ended.
// The notes say why, and where each is kept. The disabling already ran (it only
// renames), and its failure is noted too.
func (m *DockerMaker) rwAbandonRefused(id, dir string, lp *livePlace, mf Manifest, notes []string, idErr, disErr error) (agentworkspace.Returned, error) {
	refusal := fmt.Errorf("refused: the identity changed since the place was made: %w", idErr)
	out := agentworkspace.Returned{Repos: rwRefused(mf, refusal), Notes: append(slices.Clone(mf.Disabled), notes...)}
	out.Notes = append(out.Notes, fmt.Sprintf("checkout: abandon %s: the identity changed since the place was made (%s), so nothing is unpinned or removed: the place's pins stay in each repository, its bundles stay in %s, and its git directories stay in %s", id, strconv.Quote(idErr.Error()), shellQuote(filepath.Join(dir, bundlesDir)), shellQuote(filepath.Join(dir, rwGitDirsDir))))
	if disErr != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("checkout: abandon %s: the session's git entries could not all be disabled: %s", id, strconv.Quote(disErr.Error())))
	}
	out.Notes = append(out.Notes, rwGitDirNotes(id, keptGitDirs(dir, mf, func(ManifestRepo) bool { return true }))...)
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoned, d.Ended = true, true }); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	m.mu.Lock()
	delete(m.live, id)
	m.dropServicesLocked(id)
	m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	return out, nil
}

// rwAbandonUnpacked ends an abandon of an rw place whose work is not packed: its
// container is stopped or gone with nothing left to stop, or its pack failed or is
// not done. The container is ended (a stopped one after the endpoint check, a
// running one removed, as a failed kill's is), and the disable scan runs. Nothing
// is recovered: every repository's pins, every bundle and every place git
// directory stays, and the notes say so and where each is kept. The place is marked
// abandoned and ended.
func (m *DockerMaker) rwAbandonUnpacked(ctx context.Context, id, dir string, lp *livePlace, mf Manifest, cause error) (agentworkspace.Returned, error) {
	if err := m.rwEndContainer(context.WithoutCancel(ctx), lp, mf); err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	if mf.RW == nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: the rw place holds no plan to check its repositories against", id)
	}
	idErr := CheckIdentity(mf.Location, mf.RW.Identity)
	disErr := m.rwDisable(id, dir, &mf)
	// The caches go after the session's git entries are disabled, so a cache that
	// cannot be removed leaves no entry enabled; the error is returned, and a retry
	// removes the caches.
	if err := removeCaches(context.WithoutCancel(ctx), m.o.Docker, dir, &mf); err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: %w", id, errors.Join(err, disErr))
	}
	notes := []string{fmt.Sprintf("checkout: abandon %s: nothing was recovered: the place's work was not packed (%s), so its container was removed without a pack; its pins stay in each repository, its bundles stay in %s, and its git directories stay in %s", id, strconv.Quote(cause.Error()), shellQuote(filepath.Join(dir, bundlesDir)), shellQuote(filepath.Join(dir, rwGitDirsDir)))}
	if idErr != nil {
		notes = append(notes, fmt.Sprintf("checkout: abandon %s: the identity changed since the place was made (%s), so nothing is landed or unpinned either", id, strconv.Quote(idErr.Error())))
	}
	if disErr != nil {
		notes = append(notes, fmt.Sprintf("checkout: abandon %s: the session's git entries could not all be disabled: %s", id, strconv.Quote(disErr.Error())))
	}
	out := agentworkspace.Returned{Repos: rwRefused(mf, errors.New("abandoned")), Notes: append(slices.Clone(mf.Disabled), notes...)}
	out.Notes = append(out.Notes, rwGitDirNotes(id, keptGitDirs(dir, mf, func(ManifestRepo) bool { return true }))...)
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoned, d.Ended = true, true }); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	m.mu.Lock()
	delete(m.live, id)
	m.dropServicesLocked(id)
	m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	return out, nil
}

// rwAbandonPlace is Abandon's work on the rw place id, which the caller holds as
// lp with the manifest mf. The abandon is recorded before anything runs, as clone
// mode records it. Then the pack (step A), the container ended (B), the checks
// and the disabling (C, D). Nothing lands and no HEAD moves. A clean repository is
// unpinned and its bundle removed; the others keep their bundles and pins. The git
// directories go when every repository's work is in a saved bundle, and stay
// otherwise, as a kept clone does. A place with work kept is marked abandoned and
// ended, and one with nothing kept is removed.
func (m *DockerMaker) rwAbandonPlace(ctx context.Context, id, dir string, lp *livePlace, mf Manifest) (agentworkspace.Returned, error) {
	if !lp.noContainer() {
		if err := m.checkEndpoint(ctx); err != nil {
			return agentworkspace.Returned{}, err
		}
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoning = true }); err != nil {
		return agentworkspace.Returned{}, err
	}
	mf.Abandoning = true
	cctx := context.WithoutCancel(ctx)
	killErr, err := m.rwCollect(ctx, dir, lp, &mf)
	var unpacked rwUnpacked
	switch {
	case errors.As(err, &unpacked):
		return m.rwAbandonUnpacked(ctx, id, dir, lp, mf, unpacked.err)
	case err != nil:
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: %w", id, err)
	case killErr != nil:
		// A kill that failed packs nothing: its processes may still run, and the
		// container's removal stops them, so it is the unpacked path too.
		return m.rwAbandonUnpacked(ctx, id, dir, lp, mf, fmt.Errorf("the place's processes could not be stopped: %w", killErr))
	case !packed(&mf):
		return m.rwAbandonUnpacked(ctx, id, dir, lp, mf, errors.New("a repository's pack is not done"))
	}
	// The pack is done, so the container ends (a running one is closed by
	// container.Close) before any host work.
	if err := m.rwEndContainer(cctx, lp, mf); err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	var notes []string
	if mf.RW == nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: the rw place holds no plan to check its repositories against", id)
	}
	idErr := CheckIdentity(mf.Location, mf.RW.Identity)
	disErr := m.rwDisable(id, dir, &mf)
	// The caches go once the container is gone, refused or not (removeCaches), and
	// after the session's git entries are disabled: a cache that cannot be removed
	// leaves no entry enabled; the error is returned, and a retry removes the caches.
	if err := removeCaches(cctx, m.o.Docker, dir, &mf); err != nil {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: abandon %s: %w", id, errors.Join(err, disErr))
	}
	if idErr != nil {
		return m.rwAbandonRefused(id, dir, lp, mf, notes, idErr, disErr)
	}
	if disErr != nil {
		return agentworkspace.Returned{Repos: rwRefused(mf, disErr), Notes: append(slices.Clone(mf.Disabled), notes...)}, fmt.Errorf("checkout: abandon %s: %w", id, disErr)
	}

	countNotes, err := rwCountStashes(dir, &mf)
	if err != nil {
		return agentworkspace.Returned{Notes: slices.Clone(mf.Disabled)}, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	out := agentworkspace.Returned{Notes: append(slices.Clone(mf.Disabled), notes...)}
	out.Notes = append(out.Notes, countNotes...)
	out.Notes = append(out.Notes, dropNotes(&mf)...)
	out.Repos = make([]agentworkspace.ReturnedRepo, len(mf.Repos))
	kept := false
	var keptRepos []string
	for i, mr := range mf.Repos {
		rr := agentworkspace.ReturnedRepo{Path: relTo(mf.Location, mr.Path), Head: mr.StartHead, Err: "abandoned"}
		if !isClean(mr) {
			kept = true
			rr.Bundle = mr.Bundle
			if keepsClone(mr) {
				// A repository with stashes keeps its git directory even when its
				// bundle is saved: the note says where the stashes are.
				if stashCount(mr) > 0 {
					out.Notes = append(out.Notes, rwStashAbandonNote(id, dir, mr))
				}
				if mr.Bundle == "" || strings.HasPrefix(mr.Committed, "failed") || len(mr.DroppedRefs) > 0 {
					keptRepos = append(keptRepos, shellQuote(rr.Path))
				}
			}
		}
		out.Repos[i] = rr
	}
	if len(keptRepos) > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("checkout: abandon %s: the git directories of the place are kept in %s, since %s has work in no saved bundle", id, filepath.Join(dir, rwGitDirsDir), strings.Join(keptRepos, ", ")))
	}
	out.Notes = append(out.Notes, rwGitDirNotes(id, keptGitDirs(dir, mf, keepsClone))...)

	var errs []error
	for _, mr := range mf.Repos {
		if !isClean(mr) {
			continue
		}
		if err := Unpin(cctx, m.o.Git, mr.Path, id); err != nil {
			errs = append(errs, err)
		}
		if mr.Bundle != "" {
			errs = append(errs, removeTree(mr.Bundle))
		}
	}
	errs = append(errs, rwPruneGitDirs(dir, mf), removeTree(filepath.Join(dir, scratchDir)))
	os.Remove(filepath.Join(dir, bundlesDir))
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	if !kept {
		if err := removeTree(dir); err != nil {
			return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
		}
	} else if err := UpdateManifest(dir, func(d *Manifest) { d.Abandoned, d.Ended = true, true }); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	m.mu.Lock()
	delete(m.live, id)
	m.dropServicesLocked(id)
	m.mu.Unlock()
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: abandon %s: %w", id, err)
	}
	return out, nil
}
