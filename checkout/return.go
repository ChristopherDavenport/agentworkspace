package checkout

// A return carries a place's work back to the person's repositories. The pack
// runs steps A and B inside the place, and each saved bundle is then landed on
// the host. The design is docs/checkout.md, Return.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

const (
	// bundlesDir and scratchDir are the directories under a place's state
	// directory that hold the bundles a return saves and the scratch
	// directories its landings quarantine in.
	bundlesDir = "bundles"
	scratchDir = "scratch"
	// killTimeout ends the kill of the place's processes. commitTimeout,
	// refsTimeout, beyondTimeout and bundleTimeout end the commit of every
	// repository's work, the listing of a repository's refs, the count of its
	// commits past the start, and the bundle of its moved refs.
	killTimeout   = 60 * time.Second
	commitTimeout = 10 * time.Minute
	refsTimeout   = 10 * time.Minute
	beyondTimeout = 10 * time.Minute
	bundleTimeout = 10 * time.Minute
	stashTimeout  = 10 * time.Minute
	// unparsedCommit is the Committed state of a repository whose line in the
	// commit script's output is missing or does not parse, when the script exited
	// 0 or 4: its clone is kept, since the output does not say what was committed.
	unparsedCommit = "failed: unparsed output"
	// maxBundleStderr caps the standard error a bundle keeps for its message.
	maxBundleStderr = 64 << 10
	// discardsMax is how many discards a return lists; Returned.Discards says
	// how many there are in all.
	discardsMax = 200
	// maxRefName is the longest ref name validRef accepts, in bytes.
	maxRefName = 255
)

// errTooLarge is a bundle that passed DockerOptions.MaxBundle. It is terminal
// for its repository, since a retry would write the same bundle.
var errTooLarge = errors.New("checkout: bundle larger than MaxBundle")

// refsTooLarge is the error for a repository whose ref list the place's output
// cut, so some of its branches are not in the list. It is terminal for the
// repository, since a retry lists the same refs.
type refsTooLarge struct{ repo string }

// Error names the repository and the limit the list does not fit in.
func (e *refsTooLarge) Error() string {
	return fmt.Sprintf("checkout: the refs of %s do not fit in %d bytes", e.repo, container.MaxOutput)
}

// pack runs steps A and B of a return over the place lp holds, and records what
// each step did in mf and in the manifest in dir. Step A kills the place's
// processes but its sleep, then commits the work the agent left in each
// repository that has no commit recorded yet. Step B, per repository in
// manifest order, saves a bundle of the refs that moved since the start, or
// marks the repository landed when none did. A repository that cannot be packed
// is recorded with its error, and the others go on. pack returns an error only
// when step A cannot finish. Nothing is packed then, since the place may still
// be writing, and a later return tries again. A ref pack drops is recorded in its
// repository's DroppedRefs. Every call kills, whatever is already packed, so a
// return that is tried again stops the place again first; the manifest's
// Returning flag is set before the first kill.
func (m *DockerMaker) pack(ctx context.Context, ex placeExec, dir string, mf *Manifest) error {
	if err := m.beginReturn(dir, mf); err != nil {
		return err
	}
	if err := m.kill(ctx, ex, mf.SleepPID); err != nil {
		return err
	}
	return m.packRepos(ctx, ex, dir, mf)
}

// beginReturn sets the manifest's Returning flag, which is set before the first
// kill of a return and stays set until the place ends.
func (m *DockerMaker) beginReturn(dir string, mf *Manifest) error {
	if mf.Returning {
		return nil
	}
	if err := UpdateManifest(dir, func(d *Manifest) { d.Returning = true }); err != nil {
		return err
	}
	mf.Returning = true
	return nil
}

// packRepos is the pack after the kill: the commit of the place's work, then a
// bundle for each repository not bundled yet, in manifest order.
func (m *DockerMaker) packRepos(ctx context.Context, ex placeExec, dir string, mf *Manifest) error {
	if err := m.commit(ctx, ex, dir, mf); err != nil {
		return err
	}
	for i := range mf.Repos {
		if bundled(mf.Repos[i]) {
			continue
		}
		if err := m.packRepo(ctx, ex, dir, mf, i); err != nil {
			return err
		}
	}
	return nil
}

// placeExec is the exec seam of a return's pack: the calls the pack makes on the
// place's processes. A live place runs them in its container (livePlace); a
// rerun runs each as a fresh container over the place's volumes.
type placeExec interface {
	Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) (stdout, stderr []byte, exit int, err error)
	ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

var _ placeExec = (*livePlace)(nil)

// Exec runs argv in the place's container, as its Container does.
func (lp *livePlace) Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) (stdout, stderr []byte, exit int, err error) {
	return lp.c.Exec(ctx, argv, env, dir, stdin)
}

// ExecStream runs argv in the place's container, as its Container does.
func (lp *livePlace) ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return lp.c.ExecStream(ctx, argv, env, dir, stdin, stdout, stderr)
}

// bundled is whether a repository needs no pack: it is read-only, it has landed,
// it was refused for good (a retry would pack the same thing again), or an
// earlier return saved its bundle and the file is still there.
func bundled(mr ManifestRepo) bool {
	if mr.ReadOnly || mr.Landed || (mr.Err != "" && !mr.Retryable) {
		return true
	}
	if mr.Bundle == "" {
		return false
	}
	_, err := os.Stat(mr.Bundle)
	return err == nil
}

// kill ends every process in the place but its sleep, sleepPID, with
// KillScript. It returns an error wrapping ErrKillIncomplete when processes
// remain after the script's passes, naming each survivor, and a retryable
// error when the kill runs past killTimeout.
func (m *DockerMaker) kill(ctx context.Context, ex placeExec, sleepPID int) error {
	kctx, cancel := context.WithTimeout(ctx, killTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", KillScript, "sh"}, KillArgs(sleepPID, productionProc, productionKill)...)
	out, _, exit, err := ex.Exec(kctx, argv, nil, "", nil)
	if terr := timedOut(ctx, kctx, "the kill of the place's processes", killTimeout); terr != nil {
		return terr
	}
	if err != nil {
		return fmt.Errorf("checkout: kill the place's processes: %w", err)
	}
	if exit == killIncomplete {
		return fmt.Errorf("checkout: kill the place's processes: %w", killFailure(out))
	}
	if kerr := KillResult(exit); kerr != nil {
		return fmt.Errorf("checkout: kill the place's processes: %w: %s", kerr, lastLine(string(out)))
	}
	return nil
}

// timedOut is the error for a step that ran past d: what names it, and that a
// later return may try it again. It is nil when the step's context did not
// expire, or when the caller's context ended, which is not a timeout.
func timedOut(ctx, step context.Context, what string, d time.Duration) error {
	if ctx.Err() != nil || !errors.Is(step.Err(), context.DeadlineExceeded) {
		return nil
	}
	return fmt.Errorf("checkout: %s timed out after %s: the return can be tried again", what, d)
}

// commit runs CommitScript over the repositories whose commit step has not run
// yet, and records each one's Committed state. A repository is not committed
// twice: a later return must not overwrite what an earlier one found.
func (m *DockerMaker) commit(ctx context.Context, ex placeExec, dir string, mf *Manifest) error {
	var repos []CommitRepo
	var idx []int
	for i, mr := range mf.Repos {
		if mr.ReadOnly || mr.Committed != "" {
			continue
		}
		cr := CommitRepo{Dir: mr.Path, StartTree: mr.StartTree, StartHead: mr.StartHead, Gitlinks: mr.Gitlinks}
		// A clone-mode repository with recorded rules is committed by the tree's name
		// (nameFuncs), under the rules the maker recorded, not the place's own: what a
		// return carries is the tree Tree names. An rw repository, and a place made
		// before rules were recorded, keep the place's own.
		if mf.Mode != rwModeName && mr.Excludes != nil {
			var serr error
			if cr.Suffix, serr = treeSuffix(); serr != nil {
				return serr
			}
			cr.Rules = *mr.Excludes
		}
		repos = append(repos, cr)
		idx = append(idx, i)
	}
	if len(repos) == 0 {
		return nil
	}
	rw := mf.Mode == rwModeName
	out, exit, err := m.runCommit(ctx, ex, rw, mf.Location, repos)
	if err != nil {
		return err
	}
	// Each repository's state comes from its own line. A repository whose line
	// is missing or does not parse keeps its clone, since the exit status alone
	// does not say what was committed.
	states := commitStates(out, commitDirs(repos))
	trees := commitTrees(out, commitDirs(repos), states)
	// The script exits 4 when a repository failed, and a failure can be a
	// transient one (git could not start a thread under a full pids limit), so
	// each repository whose own line said failed gets one more run. Only its
	// second failure is recorded. A repository with no line is not retried.
	var again []int
	if exit == 4 {
		for k, s := range states {
			if strings.HasPrefix(s, "failed") && s != unparsedCommit {
				again = append(again, k)
			}
		}
	}
	// The repositories this run settled are recorded now. The retried ones wait
	// for their second run, so a run that cannot finish leaves them uncommitted,
	// and the next return runs them again.
	if err := recordCommits(dir, mf, idx, states, trees, lostPaths(out), again); err != nil {
		return err
	}
	if len(again) == 0 {
		return nil
	}
	retry := make([]CommitRepo, len(again))
	retryIdx := make([]int, len(again))
	for j, k := range again {
		retry[j] = repos[k]
		retryIdx[j] = idx[k]
	}
	out2, _, err := m.runCommit(ctx, ex, rw, mf.Location, retry)
	if err != nil {
		return err
	}
	states2 := commitStates(out2, commitDirs(retry))
	return recordCommits(dir, mf, retryIdx, states2, commitTrees(out2, commitDirs(retry), states2), lostPaths(out2), nil)
}

// runCommit runs CommitScript over repos under commitTimeout, in rw mode when rw
// is set, with location the person's mounted path (rw mode leaves the worktrees
// inside it), and returns its output and exit status. The script exits 0 when
// every repository was handled and 4 when one failed. Any other status means it
// did not run to its end, and a cut output lists some repositories' lines past
// the cut, so either is an error and nothing it printed is recorded: the next
// return runs the commit again.
func (m *DockerMaker) runCommit(ctx context.Context, ex placeExec, rw bool, location string, repos []CommitRepo) ([]byte, int, error) {
	cctx, cancel := context.WithTimeout(ctx, commitTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", CommitScript, "sh"}, CommitArgs(rw, location, repos)...)
	out, _, exit, err := ex.Exec(cctx, argv, nil, "", nil)
	if terr := timedOut(ctx, cctx, "the commit of the place's work", commitTimeout); terr != nil {
		return nil, 0, terr
	}
	if err != nil {
		return nil, 0, fmt.Errorf("checkout: commit the place's work: %w", err)
	}
	if exit != 0 && exit != 4 {
		return nil, 0, fmt.Errorf("checkout: the commit script exited %d: the return can be tried again", exit)
	}
	if outputCut(out) {
		return nil, 0, fmt.Errorf("checkout: the commit script's output: %w; the return can be tried again", errOutputCut)
	}
	return out, exit, nil
}

// commitDirs is the directory of each repository, in order.
func commitDirs(repos []CommitRepo) []string {
	dirs := make([]string, len(repos))
	for k, r := range repos {
		dirs[k] = r.Dir
	}
	return dirs
}

// recordCommits records the lost worktrees of a commit run's output and the
// Committed state of each repository idx names, from states in idx's order. The
// positions in skip are left out: their state is not recorded yet.
func recordCommits(dir string, mf *Manifest, idx []int, states, trees []string, lost []string, skip []int) error {
	if err := recordLost(dir, mf, lost); err != nil {
		return err
	}
	for k, i := range idx {
		if slices.Contains(skip, k) {
			continue
		}
		state, tree := states[k], trees[k]
		if err := recordRepo(dir, mf, i, func(r *ManifestRepo) { r.Committed, r.CleanTree = state, tree }); err != nil {
			return err
		}
	}
	return nil
}

// commitStates returns each repository's Committed state in dirs' order, from
// the output CommitScript printed. A failure line names its repository exactly,
// and gives "failed: <reason>". A worktree's committed, clean or left line belongs
// to the longest repository its path lies in. A repository is "committed" when
// one of its worktrees committed, else "left" when one of its worktrees was left
// with its changes (rw mode), else "clean". Only the lines ParseCommitOutput
// reads count, and a line that names no repository of the return is ignored. A
// repository with no such line is unparsedCommit. When the whole output does not
// parse, every repository is unparsedCommit.
func commitStates(out []byte, dirs []string) []string {
	states := make([]string, len(dirs))
	lines, err := ParseCommitOutput(out)
	if err != nil {
		for k := range states {
			states[k] = unparsedCommit
		}
		return states
	}
	seen := make([]bool, len(dirs))
	committed := make([]bool, len(dirs))
	left := make([]bool, len(dirs))
	failed := make([]bool, len(dirs))
	reasons := make([]string, len(dirs))
	for _, line := range lines {
		if line.State == "tree" {
			continue
		}
		if line.State == "lost" {
			// A lost worktree says nothing about its repository's commit; its
			// repository's own line does. lostPaths reads it.
			continue
		}
		if line.State == "failed" {
			for k, d := range dirs {
				if line.Dir == d {
					failed[k], seen[k], reasons[k] = true, true, line.Reason
				}
			}
			continue
		}
		k := longestDir(dirs, func(d string) bool { return line.Dir == d || strings.HasPrefix(line.Dir, d+"/") })
		if k < 0 {
			continue
		}
		seen[k] = true
		committed[k] = committed[k] || line.State == "committed"
		left[k] = left[k] || line.State == "left"
	}
	for k := range dirs {
		switch {
		case failed[k]:
			states[k] = "failed: " + reasons[k]
		case !seen[k]:
			states[k] = unparsedCommit
		case committed[k]:
			states[k] = "committed"
		case left[k]:
			states[k] = "left"
		default:
			states[k] = "clean"
		}
	}
	return states
}

// commitTrees is, for each repository in dirs' order, the tree the script gave
// for the repository's own main worktree (a tree line whose directory is the
// repository's), when the repository's state is "clean"; "" for every other.
func commitTrees(out []byte, dirs, states []string) []string {
	trees := make([]string, len(dirs))
	lines, err := ParseCommitOutput(out)
	if err != nil {
		return trees
	}
	for _, line := range lines {
		if line.State != "tree" {
			continue
		}
		for k, d := range dirs {
			if line.Dir == d && states[k] == "clean" {
				trees[k] = line.Tree
			}
		}
	}
	return trees
}

// lostPaths is the path of each worktree CommitScript reported lost, in the
// output's order. A cut or unparsed output names none.
func lostPaths(out []byte) []string {
	lines, err := ParseCommitOutput(out)
	if err != nil {
		return nil
	}
	var paths []string
	for _, line := range lines {
		if line.State == "lost" {
			paths = append(paths, line.Dir)
		}
	}
	return paths
}

// longestDir is the index of the longest of dirs that ok accepts, or -1 when
// none is.
func longestDir(dirs []string, ok func(dir string) bool) int {
	best := -1
	for k, d := range dirs {
		if ok(d) && (best < 0 || len(d) > len(dirs[best])) {
			best = k
		}
	}
	return best
}

// packRepo is step B for repository i of mf. It saves a bundle of the refs that
// moved since the start, or marks the repository landed when no commit lies
// beyond the start. A ref it drops is recorded in the repository's entry, so the
// repository stays unclean. A failure is recorded in the entry too: a bundle
// over MaxBundle is terminal, and anything else retryable.
func (m *DockerMaker) packRepo(ctx context.Context, ex placeExec, dir string, mf *Manifest, i int) error {
	// An rw repository's stashes are pointed at temporary refs first, so they are
	// listed and bundled with the moved refs (StashScript). The stashes the place
	// held at its start are the person's already, and are left out below. A linked
	// worktree shares its owner's refs/stash, so only the owner packs and lands
	// them (stashOwned); the others count none.
	stashes := -1
	shared := mf.Mode == rwModeName && !stashOwned(mf.Repos, i)
	if mf.Mode == rwModeName {
		if shared {
			stashes = 0
		} else {
			n, err := m.packStashes(ctx, ex, mf.Repos[i].Path)
			if err != nil {
				return failRepo(dir, mf, i, err, true)
			}
			stashes = n
		}
	}
	mr := mf.Repos[i]
	starts := startOIDs(mr.StartRefs, mr.StartHead)
	if mr.Snapshot != "" && !slices.Contains(starts, mr.Snapshot) {
		// A derived place's work starts at its snapshot, which is not its own.
		starts = append(starts, mr.Snapshot)
	}
	current, err := m.listRefs(ctx, ex, mr.Path)
	if err != nil {
		var big *refsTooLarge
		return failRepo(dir, mf, i, err, !errors.As(err, &big))
	}
	if mf.Mode == rwModeName {
		current = withoutStartStashes(current, mr.StartStashes)
		if shared {
			current = withoutStashRefs(current)
		}
	}
	// Only the refs that moved are carried back, so only their names are checked:
	// an old branch of the person's with an odd name, unchanged, is not dropped.
	moved, dropped := dropInvalidNames(MovedRefs(current, mr.StartRefs))
	if err := recordDropped(dir, mf, i, dropped); err != nil {
		return err
	}
	kept, err := m.beyond(ctx, ex, mr.Path, starts, moved)
	if err != nil {
		return failRepo(dir, mf, i, err, true)
	}
	if stashes >= 0 {
		// A stash is new when its commit lies past the start; only those are kept,
		// and they are what the repository's stash count is.
		k := stashRefCount(kept)
		if k > stashes {
			return failRepo(dir, mf, i, fmt.Errorf("checkout: %s has %d new stashes, but the place holds %d", mr.Path, k, stashes), true)
		}
		if err := recordRepo(dir, mf, i, func(r *ManifestRepo) { r.Stashes = &k }); err != nil {
			return err
		}
	}
	// A brought branch another carried head contains (the agent merged it) travels
	// with that head, and is left out, with a note. Only a head that is not itself
	// brought counts, so brought branches that contain each other are all kept. Not
	// in rw mode, whose refs are the person's own.
	if mf.Mode != rwModeName {
		var brought, carriers, left []string
		for _, ref := range kept {
			if strings.HasPrefix(ref, broughtPrefix) {
				brought = append(brought, ref)
			} else {
				carriers = append(carriers, ref)
			}
		}
		for _, carrier := range carriers {
			if len(brought) == 0 {
				break
			}
			past, err := m.beyond(ctx, ex, mr.Path, []string{current[carrier]}, brought)
			if err != nil {
				return failRepo(dir, mf, i, err, true)
			}
			for _, ref := range brought {
				if !slices.Contains(past, ref) {
					left = append(left, ref+" is not landed on its own: its work is in "+carrier)
					kept = slices.DeleteFunc(kept, func(k string) bool { return k == ref })
				}
			}
			brought = past
		}
		if err := recordRepo(dir, mf, i, func(r *ManifestRepo) { r.LeftOut = left }); err != nil {
			return err
		}
	}
	if len(kept) == 0 {
		return recordRepo(dir, mf, i, func(r *ManifestRepo) {
			r.Landed, r.Bundle, r.Err, r.Retryable = true, "", "", false
		})
	}
	bundle, err := m.bundle(ctx, ex, dir, repoName(mr, i), mr, kept, starts)
	if err != nil {
		return failRepo(dir, mf, i, err, !errors.Is(err, errTooLarge))
	}
	return recordRepo(dir, mf, i, func(r *ManifestRepo) {
		r.Bundle, r.Err, r.Retryable = bundle, "", false
	})
}

// withoutStartStashes is current without the temporary stash refs that name a
// stash the place started with (start holds those commits): they are the person's
// own, so they are not moved and not carried back.
func withoutStartStashes(current map[string]string, start []string) map[string]string {
	out := make(map[string]string, len(current))
	for name, oid := range current {
		if strings.HasPrefix(name, stashRefPrefix) && slices.Contains(start, oid) {
			continue
		}
		out[name] = oid
	}
	return out
}

// stashRefCount is how many of refs are temporary stash refs (stashRefPrefix).
func stashRefCount(refs []string) int {
	n := 0
	for _, ref := range refs {
		if strings.HasPrefix(ref, stashRefPrefix) {
			n++
		}
	}
	return n
}

// packStashes runs StashScript over the rw repository at repo in the place, and
// returns how many stashes the place holds there, all of them, new or not. A
// failure is returned, and a return tried again runs the script again.
func (m *DockerMaker) packStashes(ctx context.Context, ex placeExec, repo string) (int, error) {
	sctx, cancel := context.WithTimeout(ctx, stashTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", StashScript, "sh"}, StashArgs(repo)...)
	out, _, exit, err := ex.Exec(sctx, argv, nil, "", nil)
	if terr := timedOut(ctx, sctx, "counting the stashes of "+repo, stashTimeout); terr != nil {
		return 0, terr
	}
	if err != nil {
		return 0, fmt.Errorf("checkout: count the stashes of %s: %w", repo, err)
	}
	if exit != 0 {
		return 0, fmt.Errorf("checkout: count the stashes of %s: the script exited %d: %s", repo, exit, lastLine(string(out)))
	}
	n, err := ParseStash(out, repo)
	if err != nil {
		return 0, fmt.Errorf("count the stashes of %s: %w", repo, err)
	}
	return n, nil
}

// recordDropped adds the names of the refs a return dropped from repository i's
// refs to its entry, in mf and in the manifest, each once. A repository with a
// dropped ref is unclean, so its clone is kept.
func recordDropped(dir string, mf *Manifest, i int, names []string) error {
	if len(names) == 0 {
		return nil
	}
	return recordRepo(dir, mf, i, func(r *ManifestRepo) {
		for _, n := range names {
			if !slices.Contains(r.DroppedRefs, n) {
				r.DroppedRefs = append(r.DroppedRefs, n)
			}
		}
	})
}

// dropNotes is a note for each ref a return dropped from a repository's refs,
// in manifest order. The entry keeps the names, so a later return says the same.
func dropNotes(mf *Manifest) []string {
	var notes []string
	for _, mr := range mf.Repos {
		for _, name := range mr.DroppedRefs {
			notes = append(notes, fmt.Sprintf("checkout: a ref %q of %s is not a name a return carries: dropped, and its clone is kept", name, mr.Path))
		}
		for _, left := range mr.LeftOut {
			notes = append(notes, fmt.Sprintf("checkout: %s: %s", mr.Path, left))
		}
	}
	return notes
}

// listRefs lists the branches and detached-HEAD refs of the repository at repo
// in the place, each with the object it names. A list the output cut at its
// limit is a refsTooLarge error, since some refs are not in it.
func (m *DockerMaker) listRefs(ctx context.Context, ex placeExec, repo string) (map[string]string, error) {
	rctx, cancel := context.WithTimeout(ctx, refsTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", RefsScript, "sh"}, RefsArgs(repo)...)
	out, _, exit, err := ex.Exec(rctx, argv, nil, "", nil)
	if terr := timedOut(ctx, rctx, "listing the refs of "+repo, refsTimeout); terr != nil {
		return nil, terr
	}
	if err != nil {
		return nil, fmt.Errorf("checkout: list the refs of %s: %w", repo, err)
	}
	if exit != 0 {
		return nil, fmt.Errorf("checkout: list the refs of %s: the script exited %d: %s", repo, exit, lastLine(string(out)))
	}
	refs, err := ParseRefs(out)
	if errors.Is(err, errOutputCut) {
		return nil, &refsTooLarge{repo: repo}
	}
	if err != nil {
		return nil, fmt.Errorf("checkout: list the refs of %s: %w", repo, err)
	}
	return refs, nil
}

// dropInvalidNames splits names into those validRef accepts and those it
// refuses, each in the order given.
func dropInvalidNames(names []string) (valid, dropped []string) {
	for _, name := range names {
		if validRef(name) {
			valid = append(valid, name)
		} else {
			dropped = append(dropped, name)
		}
	}
	return valid, dropped
}

// validRef is whether name is a ref a return carries: a branch under refs/heads/
// with a name after the prefix, or a pin under refs/workspace-detached/ named by
// its digits. Any other ref name must hold to the rules git check-ref-format
// (git-check-ref-format(1)) gives, which are checked here in Go and no git runs:
// no component begins with "." or ends in ".lock"; no ".." and no "@{"
// anywhere; no "//"; not ending in "/" or "."; none of "~ ^ : ? * [ \" and no
// space; no byte below 0x20 and no 0x7f. Bytes at 0x80 and above are allowed, as
// git allows them. A name holds a "/", does not begin with one and is not "@",
// since it begins with one of the two prefixes. No segment of the name starts
// with "-", since a host git command would read a branch named so as an option.
// The name is at most maxRefName bytes.
func validRef(name string) bool {
	if len(name) > maxRefName {
		return false
	}
	if digits, ok := strings.CutPrefix(name, "refs/workspace-detached/"); ok {
		if !isDigits(digits) {
			return false
		}
	} else if digits, ok := strings.CutPrefix(name, stashRefPrefix); ok {
		if !isDigits(digits) {
			return false
		}
	} else if rest, ok := strings.CutPrefix(name, "refs/heads/"); !ok || rest == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || strings.IndexByte("~^:?*[\\ ", c) >= 0 {
			return false
		}
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "-") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

// beyond keeps the refs, in the order given, that have commits past the start
// oids in the repository at repo, by BeyondScript.
func (m *DockerMaker) beyond(ctx context.Context, ex placeExec, repo string, starts, refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	bctx, cancel := context.WithTimeout(ctx, beyondTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", BeyondScript, "sh"}, BeyondArgs(repo, starts, refs)...)
	out, _, exit, err := ex.Exec(bctx, argv, nil, "", nil)
	if terr := timedOut(ctx, bctx, "counting the commits of "+repo, beyondTimeout); terr != nil {
		return nil, terr
	}
	if err != nil {
		return nil, fmt.Errorf("checkout: count the commits of %s: %w", repo, err)
	}
	if exit != 0 {
		return nil, fmt.Errorf("checkout: count the commits of %s: the script exited %d: %s", repo, exit, lastLine(string(out)))
	}
	counts, err := ParseBeyond(out)
	if err != nil {
		return nil, fmt.Errorf("checkout: count the commits of %s: %w", repo, err)
	}
	var keep []string
	for _, ref := range refs {
		n, ok := counts[ref]
		if !ok {
			return nil, fmt.Errorf("checkout: count the commits of %s: no count for %s", repo, ref)
		}
		if n > 0 {
			keep = append(keep, ref)
		}
	}
	return keep, nil
}

// repoName is the name a repository's bundle and scratch directory take in the
// state directory: its clone's base name, or, for an rw repository that has no
// clone, its index in the manifest.
func repoName(mr ManifestRepo, i int) string {
	if mr.Clone != "" {
		return filepath.Base(mr.Clone)
	}
	return "r" + strconv.Itoa(i)
}

// bundle writes the bundle of the moved refs of mr's repository, with the start
// oids as its prerequisites, by BundleScript, into dir's bundles directory under
// name (repoName). It streams to a temporary file that is renamed when
// complete. A bundle larger than MaxBundle cancels the exec and returns
// errTooLarge. Any other failure removes the temporary file.
func (m *DockerMaker) bundle(ctx context.Context, ex placeExec, dir, name string, mr ManifestRepo, moved, starts []string) (string, error) {
	bdir := filepath.Join(dir, bundlesDir)
	if err := os.MkdirAll(bdir, 0o700); err != nil {
		return "", fmt.Errorf("checkout: bundles directory: %w", err)
	}
	final := filepath.Join(bdir, name+".bundle")
	argv := append([]string{"/bin/sh", "-c", BundleScript, "sh"}, BundleArgs(mr.Path)...)
	if err := m.streamBundle(ctx, ex, mr.Path, argv, bytes.NewReader(BundleInput(moved, starts)), final); err != nil {
		return "", err
	}
	return final, nil
}

// streamBundle runs argv in the place and streams its standard output, a
// bundle, to a temporary file beside final, which is renamed to final when the
// script has exited 0 and the file is synced. A bundle larger than MaxBundle
// cancels the exec and returns errTooLarge. Any other failure removes the
// temporary file. repo names the repository in messages.
func (m *DockerMaker) streamBundle(ctx context.Context, ex placeExec, repo string, argv []string, stdin io.Reader, final string) error {
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("checkout: bundle %s: %w", repo, err)
	}
	bctx, cancel := context.WithTimeout(ctx, bundleTimeout)
	defer cancel()
	sink := &bundleSink{w: f, max: m.o.MaxBundle, cancel: cancel}
	var stderr boundedBuf
	stderr.max = maxBundleStderr
	exit, err := ex.ExecStream(bctx, argv, nil, "", stdin, sink, &stderr)
	if terr := timedOut(ctx, bctx, "the bundle of "+repo, bundleTimeout); terr != nil {
		f.Close()
		os.Remove(tmp)
		return terr
	}
	if err == nil && exit != 0 {
		err = fmt.Errorf("checkout: bundle %s: the script exited %d: %s", repo, exit, lastLine(string(stderr.buf)))
	}
	if err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if sink.over {
		os.Remove(tmp)
		return errTooLarge
	}
	if err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("checkout: bundle %s: %w", repo, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("checkout: bundle %s: %w", repo, err)
	}
	return nil
}

// bundleSink writes a bundle's bytes to w. Past max bytes it cancels the exec
// through cancel, and refuses the write, and over is then set.
type bundleSink struct {
	w      io.Writer
	max    int64
	n      int64
	cancel context.CancelFunc
	over   bool
}

// Write writes p to the bundle file, or refuses it once the bundle would pass
// max.
func (s *bundleSink) Write(p []byte) (int, error) {
	if s.over || s.n+int64(len(p)) > s.max {
		s.over = true
		s.cancel()
		return 0, errTooLarge
	}
	n, err := s.w.Write(p)
	s.n += int64(n)
	return n, err
}

// boundedBuf keeps the first max bytes written to it and drops the rest, so a
// command's standard error can be quoted in a message without growing.
type boundedBuf struct {
	buf []byte
	max int
}

// Write keeps what fits under max and reports all of p as written.
func (b *boundedBuf) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// failRepo records err as repository i's error for the return. The repository
// has no bundle from this pack, so any bundle the entry names is forgotten.
func failRepo(dir string, mf *Manifest, i int, err error, retryable bool) error {
	return recordRepo(dir, mf, i, func(r *ManifestRepo) {
		r.Bundle, r.Err, r.Retryable = "", err.Error(), retryable
	})
}

// Return carries the place id's work back. It stops the place's processes and
// packs what is not yet packed, lands each saved bundle in its repository, one
// repository at a time, and then ends the place when nothing is left to retry.
// Its result lists each repository, what the place changed outside its
// repositories (the discards), and what a person must review. A repository
// whose landing failed with a retryable error keeps the place: Return then
// returns the partial result with an error naming those repositories, and a
// later call tries them again, stopping the place first again. A repository
// refused for good keeps its bundle and its pins, and its clone too when its
// commit or its pack failed. The place takes no Fetch once a Return has begun.
func (m *DockerMaker) Return(ctx context.Context, id string) (agentworkspace.Returned, error) {
	// The runs on the place end first (the lock order is in runTurnKey). The place is
	// marked first, so a run that starts now is refused and not waited for.
	defer m.markEnding(id)()
	m.cancelRuns(id)
	runTurn, err := m.takeTurn(ctx, runTurnKey(id))
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	defer runTurn()
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	defer release()
	lp, mf, err := m.place(ctx, id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	if !mf.Made {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is not made: its Make did not finish, so there is no work to return", id)
	}
	// An abandon that began packs and keeps the work, and lands none of it; a
	// return of that place would land it, so it is finished by Abandon alone.
	if mf.Abandoning {
		return agentworkspace.Returned{}, fmt.Errorf("checkout: place %s is being abandoned; call Abandon again to finish", id)
	}
	return m.returnPlace(ctx, id, lp, mf)
}

// returnPlace is Return's work on the made place id, which the maker holds as
// lp with the manifest mf. The caller holds the place's turn. On success, or when
// no repository is left to retry, the place ends and lp's lock is released; when
// the return must be tried again, or fails, the place stays held.
func (m *DockerMaker) returnPlace(ctx context.Context, id string, lp *livePlace, mf Manifest) (agentworkspace.Returned, error) {
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.Returned{}, err
	}
	if mf.Mode == rwModeName {
		return m.rwReturnPlace(ctx, id, dir, lp, mf)
	}
	pre, err := m.stopAndPack(ctx, id, dir, lp, &mf)
	pre.LostWorktrees = slices.Clone(mf.LostWorktrees)
	if err != nil {
		return pre, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	out, err := m.finishReturn(ctx, id, dir, mf, lp, pre)
	if err != nil {
		return out, err
	}
	m.forget(id)
	if err := lp.lock.Unlock(); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	return out, nil
}

// stopAndPack stops the place id, whose container lp holds, and packs it. A live
// container is stopped first, and a kill that cannot finish, cannot start or does
// not exit 0 leaves processes running in it. A container that is gone or stopped,
// or that this maker closed, has nothing to stop. In each of those cases the pack
// runs in fresh containers over the place's volumes (rerunPack), unless every
// repository is packed already. The result names the worktrees a rerun lost and
// says why it ran; it is returned beside an error when the pack cannot finish.
func (m *DockerMaker) stopAndPack(ctx context.Context, id, dir string, lp *livePlace, mf *Manifest) (agentworkspace.Returned, error) {
	var pre agentworkspace.Returned
	if !mf.Rerun && !lp.noContainer() {
		running, err := m.containerRunning(ctx, lp.c.ID())
		if err != nil {
			return pre, err
		}
		if err := m.beginReturn(dir, mf); err != nil {
			return pre, err
		}
		if running {
			kerr := m.kill(ctx, lp, mf.SleepPID)
			if kerr == nil {
				return pre, m.packRepos(ctx, lp, dir, mf)
			}
			if ctx.Err() != nil {
				return pre, kerr
			}
			pre.Notes = []string{fmt.Sprintf("checkout: return %s: the place's processes could not be stopped (%s), so its pack ran again in fresh containers over its volumes", id, strconv.Quote(kerr.Error()))}
		} else {
			pre.Notes = []string{fmt.Sprintf("checkout: return %s: the place's container is gone, so its pack ran again in fresh containers over its volumes", id)}
		}
	}
	return m.rerunPack(ctx, id, dir, lp, mf, pre)
}

// rerunPack packs the place id without its container: the container lp holds is
// ended, and the pack runs in fresh containers over the place's volumes (oneShotOf),
// unless every repository is packed already, when nothing runs. Rerun is recorded
// in the manifest before the container is ended, so a crash after that resumes with
// the rerun. pre is what the caller already reports; the lost worktrees are added.
func (m *DockerMaker) rerunPack(ctx context.Context, id, dir string, lp *livePlace, mf *Manifest, pre agentworkspace.Returned) (agentworkspace.Returned, error) {
	if err := m.beginReturn(dir, mf); err != nil {
		return pre, err
	}
	if !mf.Rerun {
		if err := UpdateManifest(dir, func(d *Manifest) { d.Rerun = true }); err != nil {
			return pre, err
		}
		mf.Rerun = true
	}
	if !lp.noContainer() {
		if err := lp.c.Close(context.WithoutCancel(ctx)); err != nil {
			return pre, fmt.Errorf("end the container: %w", err)
		}
		lp.ended = true
	}
	if packed(mf) {
		return pre, nil
	}
	ex, lost, err := m.oneShotOf(ctx, id, mf)
	if err != nil {
		return pre, err
	}
	if err := recordLost(dir, mf, lost); err != nil {
		return pre, err
	}
	pre.LostWorktrees = slices.Clone(mf.LostWorktrees)
	return pre, m.packRepos(ctx, ex, dir, mf)
}

// noContainer is whether lp has no container to stop: none was attached, or this
// maker closed it.
func (lp *livePlace) noContainer() bool { return lp.c == nil || lp.ended }

// packed is whether a pack has nothing left to run: every repository has had its
// commit step, and each is bundled, landed, read-only or refused for good (bundled).
func packed(mf *Manifest) bool {
	for _, mr := range mf.Repos {
		if mr.ReadOnly {
			continue
		}
		if mr.Committed == "" || !bundled(mr) {
			return false
		}
	}
	return true
}

// checkEndpoint refuses a docker endpoint that is not this machine's. A container
// that docker does not hold is gone only on this machine, so every check that
// reads a container's absence checks the endpoint first, and touches nothing when
// it fails.
func (m *DockerMaker) checkEndpoint(ctx context.Context) error {
	if err := container.CheckLocalEndpoint(ctx, m.o.Docker); err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	return nil
}

// containerRunning is whether docker runs the container id. A container docker
// holds stopped, or does not hold, is not running. The endpoint is checked first.
func (m *DockerMaker) containerRunning(ctx context.Context, id string) (bool, error) {
	if err := m.checkEndpoint(ctx); err != nil {
		return false, err
	}
	out, err := runDocker(ctx, m.o.Docker, nil, "inspect", "-f", "{{.State.Running}} {{.State.Status}}", id)
	if err != nil {
		if noSuchContainer(err) {
			return false, nil
		}
		return false, fmt.Errorf("checkout: the place's container: %w", err)
	}
	return strings.HasPrefix(strings.TrimSpace(string(out)), "true"), nil
}

// noSuchContainer is whether err is docker's report that it holds no such
// container or object.
func noSuchContainer(err error) bool {
	return strings.Contains(err.Error(), "No such")
}

// finishReturn ends a return once its pack has run: each saved bundle lands, the
// result reports each repository, and the place ends when nothing is left to retry.
// lp is the place, or nil for a rerun a sweep runs without one. pre is what
// stopAndPack already reports. The caller releases the place's lock when no error
// comes back, and holds it otherwise.
func (m *DockerMaker) finishReturn(ctx context.Context, id, dir string, mf Manifest, lp *livePlace, pre agentworkspace.Returned) (agentworkspace.Returned, error) {
	// Each saved bundle lands, in manifest order. A refusal from an earlier
	// return stays a refusal, so it is not landed again. The notes of the refs
	// dropped so far come from the entries, so each return says them again.
	out := pre
	// The lost worktrees are the manifest's, so a return that is tried again
	// reports those an earlier one found.
	out.LostWorktrees = slices.Clone(mf.LostWorktrees)
	out.Notes = append(out.Notes, dropNotes(&mf)...)
	for i, mr := range mf.Repos {
		if mr.Landed || mr.Bundle == "" || (mr.Err != "" && !mr.Retryable) {
			continue
		}
		landed, err := m.land(ctx, dir, id, &mf, i)
		if err != nil {
			return out, fmt.Errorf("checkout: return %s: %w", id, err)
		}
		out.Notes = append(out.Notes, landed.Notes...)
	}

	// An rw repository's HEAD moves to the work it landed, when that is safe
	// (rwRefresh). Each attempt tries again, since a later one may find it safe.
	if mf.Mode == rwModeName {
		for _, mr := range mf.Repos {
			out.Notes = append(out.Notes, rwRefresh(ctx, m.o.Git, dir, mr)...)
			out.Notes = append(out.Notes, rwStashNotes(id, mr)...)
			out.Notes = append(out.Notes, rwLeftNotes(mr)...)
		}
	}

	// Each repository reports from the manifest, where its landing is recorded,
	// so a repository that landed in an earlier return reports what that landing
	// made, and each review item is said once.
	out.Repos = make([]agentworkspace.ReturnedRepo, len(mf.Repos))
	pending := slices.ContainsFunc(mf.Repos, func(mr ManifestRepo) bool { return mr.Retryable })
	var retried []string
	for i, mr := range mf.Repos {
		out.Review = append(out.Review, mr.LandedReview...)
		rr := agentworkspace.ReturnedRepo{Path: relTo(mf.Location, mr.Path), Branch: mr.LandedBranch, Head: mr.LandedHead, Commits: mr.LandedCommits}
		if mf.Mode == rwModeName {
			if branch, head, ok := rwReportHead(ctx, m.o.Git, mr); ok {
				rr.Branch, rr.Head = branch, head
			}
		}
		if rr.Head == "" {
			rr.Head = mr.StartHead
		}
		rr.Err, rr.Retryable = mr.Err, mr.Retryable
		// A failed commit is an error even when nothing else moved. A later
		// return does not run the commit again, so the commit's failure is not
		// retryable; a landing's error keeps the retryable flag it has.
		if strings.HasPrefix(mr.Committed, "failed") {
			cerr := "commit " + mr.Committed
			if rr.Err != "" {
				cerr += "; " + rr.Err
			}
			rr.Err = cerr
		}
		// A clone is named only when it is on disk after this return, and only
		// for a repository that is not clean. A return that must be tried again
		// removes nothing; otherwise cleanup removes every clone keepsClone does
		// not name.
		if len(mr.Returned) > 0 {
			rr.Held = true
			rr.Head = heldHead(mr)
			rr.Tree = m.hostTree(ctx, filepath.Join(dir, returnedDir, filepath.Base(mr.Clone)+".git"), rr.Head)
			for _, h := range mr.Returned {
				if h.OID != rr.Head {
					rr.Unnamed = append(rr.Unnamed, h.Ref)
				}
			}
		} else if mf.DerivedFrom == "" && mf.Mode != rwModeName && mr.LandedHead != "" {
			for _, lr := range mr.LandedRefs {
				if lr.Branch != mr.LandedBranch {
					rr.Unnamed = append(rr.Unnamed, "refs/heads/"+lr.Branch)
				}
			}
			// The tree of the commit the return landed, as the host lists it in the
			// person's repository.
			rr.Tree = m.hostTree(ctx, mr.Path, mr.LandedHead)
		} else {
			rr.Tree = unchangedTree(mf, mr)
		}
		if !isClean(mr) {
			if pending || keepsClone(mr) {
				rr.Clone = mr.Clone
			}
			if !mr.Retryable {
				rr.Bundle = mr.Bundle
			}
		}
		out.Repos[i] = rr
		if mr.Retryable {
			retried = append(retried, rr.Path)
		}
	}

	if mf.OutsideUpper != "" {
		dl, err := Discards(ctx, mf.OutsideUpper, mf.Location, discardsMax)
		if err != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("checkout: the files changed outside the repositories could not all be listed: %s", strconv.Quote(err.Error())))
		}
		out.Discards = dl
	}

	if len(retried) > 0 {
		return out, fmt.Errorf("checkout: return %s is not finished, and %s can be returned again", id, strings.Join(retried, ", "))
	}
	if mf.Mode == rwModeName {
		return m.rwEnd(ctx, id, dir, lp, mf, out)
	}

	// Nothing is left to retry. The container goes first, then the overlays.
	// A clean repository's pins and clone go; a repository refused for good
	// keeps its bundle and its pins, and its clone too when its commit or its
	// pack failed, or a ref of it was dropped.
	cctx := context.WithoutCancel(ctx)
	if lp != nil && lp.c != nil && !lp.ended {
		if err := lp.c.Close(cctx); err != nil {
			return out, fmt.Errorf("checkout: return %s: end the container: %w", id, err)
		}
		lp.ended = true
	}
	var errs []error
	// The caches go before the overlays are judged: a cache holds no work, so it is
	// removed even when an overlay with work is kept (removeCaches).
	if err := removeCaches(cctx, m.o.Docker, dir, &mf); err != nil {
		errs = append(errs, err)
	}
	note, err := m.endOverlays(cctx, id, &mf, dir)
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	if err != nil {
		errs = append(errs, err)
	}
	held := false
	if mf.DerivedFrom != "" {
		// The kept quarantine's work is in returned/ now. The directory stays while
		// work is held, with the pin, the pins in the person's repository (the held
		// work borrows what they keep) and the manifest, until the work is brought,
		// landed or dropped.
		errs = append(errs, removeTree(filepath.Join(dir, quarantineDir)))
		for _, mr := range mf.Repos {
			if len(mr.Returned) > 0 {
				held = true
				out.Notes = append(out.Notes, heldNotes(mr)...)
			}
		}
	}
	kept := held
	for _, mr := range mf.Repos {
		if isClean(mr) {
			if !held {
				if err := Unpin(cctx, m.o.Git, mr.Path, id); err != nil {
					errs = append(errs, err)
				}
			}
			errs = append(errs, removeTree(mr.Clone))
			if mr.Bundle != "" {
				errs = append(errs, removeTree(mr.Bundle))
			}
			continue
		}
		kept = true
		if keepsClone(mr) {
			continue
		}
		errs = append(errs, removeTree(mr.Clone))
	}
	errs = append(errs, removeTree(filepath.Join(dir, scratchDir)), removeTree(filepath.Join(dir, runsDir)))
	// What was fetched goes too, the container that mounted a copy being gone.
	errs = append(errs, removeTree(filepath.Join(dir, fetchedDir)), removeTree(filepath.Join(dir, fetchedMountedDir)))
	// The bundles directory goes only when every bundle in it was landed.
	os.Remove(filepath.Join(dir, bundlesDir))
	// The place ends only when its cleanup had no error. With one, the manifest
	// stays, so the next return or sweep finishes the cleanup from it.
	if err := errors.Join(errs...); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	if mf.DerivedFrom != "" && !held {
		// What is kept is named by the result's Repos already.
		if _, err := m.endDerived(cctx, id, dir, mf, endReturned); err != nil {
			return out, fmt.Errorf("checkout: return %s: %w", id, err)
		}
		return out, nil
	}
	if !kept {
		if err := removeTree(dir); err != nil {
			return out, fmt.Errorf("checkout: return %s: %w", id, err)
		}
		return out, nil
	}
	if err := UpdateManifest(dir, func(d *Manifest) {
		d.Ended = true
		if held {
			// A place a sweep returned has waited since it began to rest.
			d.HeldSince = cmp.Or(d.RestingSince, time.Now().UTC())
		}
	}); err != nil {
		return out, fmt.Errorf("checkout: return %s: %w", id, err)
	}
	return out, nil
}

// unchangedTree is the tree of a repository a return found with nothing new: the
// tree the commit step computed for the clean main worktree (mr.CleanTree), under
// the rules the maker recorded, which is the name a plan run over the unchanged
// place records, since the snapshot and the commit step name a tree with the same
// function. That is the start tree when the files are as they started, whether or
// not the start had uncommitted changes, and the head's tree when they were
// brought back to it. It is "" unless that holds of the files: a clone-mode place
// made here, not derived (its start tree is its source's) and not rw (the files
// are the person's, which may differ with no commit); the commit step found the
// worktree clean, no ref moved, nothing was held or landed and the repository is
// done; the excludes were recorded; and the step reported a tree (a place whose
// commit step ran before it did names none). The value is the script's, taken as
// a snapshot's tree is (parseSnapshot): checked to be an object name, and, when it
// is not the start tree, nothing more.
func unchangedTree(mf Manifest, mr ManifestRepo) string {
	if mf.DerivedFrom != "" || mf.Mode == rwModeName || mr.ReadOnly || !isClean(mr) ||
		mr.Committed != "clean" || mr.Bundle != "" || mr.LandedHead != "" || len(mr.Returned) > 0 ||
		mr.Excludes == nil || !validOID(mr.CleanTree, mr.StartHead) {
		return ""
	}
	return mr.CleanTree
}

// hostTree is the tree oid of the commit head in the repository repo, read by host git,
// or "" when head is not an object name or the repository does not have it.
func (m *DockerMaker) hostTree(ctx context.Context, repo, head string) string {
	if !validOID(head, "") {
		return ""
	}
	out, err := m.o.Git.Run(ctx, repo, "rev-parse", "--verify", "--quiet", head+"^{tree}")
	if err != nil {
		return ""
	}
	tree := strings.TrimSpace(string(out))
	if !validOID(tree, head) {
		return ""
	}
	return tree
}

// forget drops the place id from the places the maker holds, once it has ended.
func (m *DockerMaker) forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.live, id)
	m.dropServicesLocked(id)
}

// endOverlays ends the overlays of place id, which a return or an abandon has
// finished with. The place's caches are removed first (removeCaches), so no cache
// overlay is among those judged here. A kept repository with no saved bundle, or
// whose commit failed, has work that lives only in its overlay, so the overlays stay
// with the state directory, and the returned note says why. Otherwise they are
// removed, and the note is "".
func (m *DockerMaker) endOverlays(ctx context.Context, id string, mf *Manifest, dir string) (string, error) {
	var unsaved []string
	for _, mr := range mf.Repos {
		if !isClean(mr) && (mr.Bundle == "" || strings.HasPrefix(mr.Committed, "failed")) {
			unsaved = append(unsaved, relTo(mf.Location, mr.Path))
		}
	}
	if len(unsaved) > 0 {
		return fmt.Sprintf("checkout: the overlays of %s are kept, since %s has work in no saved bundle (its commit failed or its work was not packed): a worktree under an ignored directory lives only in its overlay", id, strings.Join(unsaved, ", ")), nil
	}
	return "", RemoveOverlays(ctx, m.o.Docker, id, mf.ContainerName, mf.ImageID, filepath.Join(dir, overlaysDir))
}

// land lands repository i's saved bundle in the person's repository, and records
// the outcome in mf and in the manifest: Landed when the work landed, else the
// landing's error and whether another return may get past it. A request Land
// refuses outright is an error.
func (m *DockerMaker) land(ctx context.Context, dir, id string, mf *Manifest, i int) (Landed, error) {
	if mf.DerivedFrom != "" {
		return m.holdReturned(ctx, dir, mf, i)
	}
	mr := mf.Repos[i]
	scratch := filepath.Join(dir, scratchDir, repoName(mr, i))
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return Landed{}, fmt.Errorf("checkout: scratch directory: %w", err)
	}
	req := LandRequest{
		Repo:        mr.Path,
		Bundle:      mr.Bundle,
		ID:          id,
		StartHead:   mr.StartHead,
		StartBranch: mr.StartBranch,
		StartRefs:   mr.StartRefs,
		Scratch:     scratch,
	}
	if mr.From != "" {
		req.From = []string{mr.From}
	}
	landed, err := Land(ctx, m.o.Git, req)
	if err != nil {
		return Landed{}, err
	}
	landed.Review = locationReview(mf.Location, mr.Path, landed.Review)
	if err := recordRepo(dir, mf, i, func(r *ManifestRepo) {
		r.Landed = landed.Repo.Err == ""
		r.Err, r.Retryable = landed.Repo.Err, landed.Repo.Retryable
		r.LandedBranch, r.LandedHead, r.LandedCommits = landed.Repo.Branch, landed.Repo.Head, landed.Repo.Commits
		r.LandedReview = landed.Review
		r.LandedRefs = landed.Refs
	}); err != nil {
		return landed, err
	}
	return landed, nil
}

// locationReview makes the review items of the repository at repo relative to
// the location, as ReviewItem.Path says. Land names them relative to the
// repository, so a repository at sub under the location names its item x as
// sub/x; the repository at the location itself keeps them as they are.
func locationReview(location, repo string, items []agentworkspace.ReviewItem) []agentworkspace.ReviewItem {
	rel := relTo(location, repo)
	if rel == "." || len(items) == 0 {
		return items
	}
	out := make([]agentworkspace.ReviewItem, len(items))
	for k, item := range items {
		item.Path = path.Join(rel, item.Path)
		out[k] = item
	}
	return out
}

// isClean is whether a repository is done: it landed without an error, its
// commit step did not fail, no ref of it was dropped, and its place git directory
// holds no stash (a stash is work the person's tree no longer shows). Any other
// repository keeps what it needs.
func isClean(mr ManifestRepo) bool {
	return mr.Landed && mr.Err == "" && !strings.HasPrefix(mr.Committed, "failed") && len(mr.DroppedRefs) == 0 && stashCount(mr) == 0 && !mr.StashUnknown
}

// stashCount is how many stashes the pack counted in repository mr's place git
// directory, or 0 when none was counted.
func stashCount(mr ManifestRepo) int {
	if mr.Stashes == nil {
		return 0
	}
	return *mr.Stashes
}

// keepsClone is whether a finished return keeps repository mr's clone: the
// repository is not clean, and it has no saved bundle, its commit failed, a ref
// of it was dropped, or it has stashes, whose bundle is no reason to lose the
// place git directory they are in. Any other clone is removed.
func keepsClone(mr ManifestRepo) bool {
	return !isClean(mr) && (mr.Bundle == "" || strings.HasPrefix(mr.Committed, "failed") || len(mr.DroppedRefs) > 0 || stashCount(mr) > 0 || mr.StashUnknown)
}

// removeTree removes the file or directory at p. A p that is already gone is not
// an error. A directory without write permission (a staged module cache, a build
// step that made its own) is made writable first, so RemoveAll does not fail on it
// forever; see makeWritable.
func removeTree(p string) error {
	if err := makeWritable(p); err != nil {
		return fmt.Errorf("checkout: remove %s: %w", p, err)
	}
	if err := os.RemoveAll(p); err != nil {
		return fmt.Errorf("checkout: remove %s: %w", p, err)
	}
	return nil
}

// makeWritable gives each directory under p, and p itself when it is one, owner
// read, write and search permission. filepath.WalkDir does not follow a link: a
// link is an entry of its own, and it is never chmodded, so nothing outside the
// tree a link names is changed. A directory is changed before its entries are
// read, so one without read permission can be listed. An error the walk meets is
// left for RemoveAll to report.
func makeWritable(p string) error {
	return filepath.WalkDir(p, func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		fi, err := os.Lstat(name)
		if err != nil || !fi.IsDir() {
			return nil
		}
		if fi.Mode().Perm()&0o700 != 0o700 {
			if err := os.Chmod(name, fi.Mode().Perm()|0o700); err != nil {
				return fmt.Errorf("make %s writable: %w", name, err)
			}
		}
		return nil
	})
}

// recordRepo applies update to repository i of mf, in memory and in the
// manifest in dir. The manifest's entry is found by its path, which no two
// repositories of a place share.
func recordRepo(dir string, mf *Manifest, i int, update func(*ManifestRepo)) error {
	repo := mf.Repos[i].Path
	update(&mf.Repos[i])
	return UpdateManifest(dir, func(d *Manifest) {
		for j := range d.Repos {
			if d.Repos[j].Path == repo {
				update(&d.Repos[j])
			}
		}
	})
}
