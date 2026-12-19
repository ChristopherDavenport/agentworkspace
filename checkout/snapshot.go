package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// snapshotTimeout ends one snapshot call in the place. The tree and the commit
// are written by one call and the bundle streamed by another.
const snapshotTimeout = 10 * time.Minute

// snapshotRefPrefix is where the bundle step holds the snapshot commit while the
// bundle is made: git bundle needs a ref, and takes no bare oid. The ref is
// removed again, also when the step fails, and the bundle lists it as a detached
// head, which an intake accepts.
const snapshotRefPrefix = "refs/workspace-detached/snapshot-"

// SnapshotScript writes, in one repository of a running place, the tree of its
// work as a commit would record it (CommitScript's temporary index, add -A and
// gitlinks), without touching the place's own index, HEAD, refs, stash or
// work tree. When that tree is the start tree it prints "clean <tree>". Else it
// writes a commit of the tree with HEAD as its parent, as the repository's
// identity or agentworkspace's with a fixed date, and prints
// "commit <tree> <commit>". The commit is an object with no ref. Its arguments
// are SnapshotArgs. Hooks never run.
const SnapshotScript = hostGit + `nl='
'
` + treeFuncs + `dir=$1 start_tree=$2
n=$3
shift 3
if ! tree_of "$dir" "$n" "$@"; then
	echo "git could not write the tree of $dir" >&2
	exit 1
fi
if [ "$t_tree" = "$start_tree" ]; then
	printf 'clean %s\n' "$t_tree"
	exit 0
fi
head=$(g -C "$dir" rev-parse --verify -q 'HEAD^{commit}') || exit 1
name=$(g -C "$dir" config user.name) || name=agentworkspace
mail=$(g -C "$dir" config user.email) || mail=agentworkspace@localhost
commit=$(GIT_AUTHOR_NAME=$name GIT_AUTHOR_EMAIL=$mail GIT_AUTHOR_DATE='@0 +0000' \
	GIT_COMMITTER_NAME=$name GIT_COMMITTER_EMAIL=$mail GIT_COMMITTER_DATE='@0 +0000' \
	g -C "$dir" commit-tree "$t_tree" -p "$head" -m 'agentworkspace: snapshot') || exit 1
printf 'commit %s %s\n' "$t_tree" "$commit"
`

// SnapshotArgs are the arguments of SnapshotScript: the repository's directory,
// its start tree, the number of its gitlinks, then each gitlink's path and
// commit, in path order.
func SnapshotArgs(r CommitRepo) []string {
	paths := slices.Sorted(maps.Keys(r.Gitlinks))
	args := []string{r.Dir, r.StartTree, strconv.Itoa(len(paths))}
	for _, p := range paths {
		args = append(args, p, r.Gitlinks[p])
	}
	return args
}

// SnapshotBundleScript holds the commit its second argument names under the
// ref its third argument names, writes a bundle of the ref past the start
// commit (its fourth argument) to standard output, and removes the ref again,
// whatever the bundle's outcome. Its first argument is the repository's
// directory.
const SnapshotBundleScript = hostGit + `dir=$1 commit=$2 ref=$3 start=$4
g -C "$dir" update-ref "$ref" "$commit" || exit 1
rc=0
g -C "$dir" bundle create - "$ref" "^$start" || rc=$?
g -C "$dir" update-ref -d "$ref" || rc=1
exit $rc
`

// snapshotDropScript removes the ref its second argument names in the
// repository its first names. A ref that is not there is not a failure.
const snapshotDropScript = hostGit + `g -C "$1" update-ref -d "$2"
`

// snapshot is what one repository's snapshot left on the host.
type snapshot struct {
	// Clean is whether the work's tree is the start tree: there is nothing to
	// carry, and Commit is the start commit.
	Clean bool
	// Tree is the work's tree.
	Tree string
	// Commit is the snapshot commit, or the start commit when Clean.
	Commit string
	// Bundle is the host path of the bundle of the snapshot past the start
	// commit, "" when Clean.
	Bundle string
}

// snapshotRepo takes the snapshot of rc's repository in the running place
// through ex, and writes its bundle to bundlePath. Everything it runs in the
// place leaves the place as it was: its index, HEAD, branches, stash and work
// tree are not touched, the temporary index is removed by the script, and the
// ref the bundle needs is removed again, also on failure. A bundle past
// MaxBundle is errTooLarge, as a return's.
//
// What the place prints is untrusted: the tree and commit are each checked to be
// a full object name of the repository's hash length before anything uses them
// in a command line, and a tree that a clean line names must be the start tree.
func (m *DockerMaker) snapshotRepo(ctx context.Context, ex placeExec, rc ManifestRepo, bundlePath string) (snap snapshot, err error) {
	if !validOID(rc.StartHead, "") || !validOID(rc.StartTree, rc.StartHead) {
		return snapshot{}, fmt.Errorf("checkout: snapshot of %s: the manifest has no start head and start tree", rc.Path)
	}
	repo := CommitRepo{Dir: rc.Path, StartTree: rc.StartTree, StartHead: rc.StartHead, Gitlinks: rc.Gitlinks}
	sctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	argv := append([]string{"/bin/sh", "-c", SnapshotScript, "sh"}, SnapshotArgs(repo)...)
	out, _, exit, err := ex.Exec(sctx, argv, nil, "", nil)
	if terr := timedOut(ctx, sctx, "the snapshot of "+rc.Path, snapshotTimeout); terr != nil {
		return snapshot{}, terr
	}
	if err != nil {
		return snapshot{}, fmt.Errorf("checkout: snapshot of %s: %w", rc.Path, err)
	}
	if exit != 0 {
		return snapshot{}, fmt.Errorf("checkout: snapshot of %s: the script exited %d", rc.Path, exit)
	}
	if outputCut(out) {
		return snapshot{}, fmt.Errorf("checkout: snapshot of %s: %w", rc.Path, errOutputCut)
	}
	snap, err = parseSnapshot(string(out), rc)
	if err != nil {
		return snapshot{}, fmt.Errorf("checkout: snapshot of %s: %w", rc.Path, err)
	}
	if snap.Clean {
		return snap, nil
	}

	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return snapshot{}, err
	}
	ref := snapshotRefPrefix + hex.EncodeToString(id[:])
	defer func() {
		// The bundle script removes the ref itself; this runs in case it did not
		// get that far, and a failure to remove it is an error of the snapshot.
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer dcancel()
		dargv := []string{"/bin/sh", "-c", snapshotDropScript, "sh", rc.Path, ref}
		if _, _, exit, derr := ex.Exec(dctx, dargv, nil, "", nil); derr != nil || exit != 0 {
			err = errors.Join(err, fmt.Errorf("checkout: snapshot of %s: could not remove %s from the place (%v, exit %d)", rc.Path, ref, derr, exit))
		}
	}()
	bargv := []string{"/bin/sh", "-c", SnapshotBundleScript, "sh", rc.Path, snap.Commit, ref, rc.StartHead}
	if err := m.streamBundle(ctx, ex, rc.Path, bargv, nil, bundlePath); err != nil {
		return snapshot{}, err
	}
	snap.Bundle = bundlePath
	return snap, nil
}

// parseSnapshot reads SnapshotScript's one line of output and checks each
// object name in it.
func parseSnapshot(out string, rc ManifestRepo) (snapshot, error) {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 1 {
		return snapshot{}, fmt.Errorf("the script printed %d lines, want one", len(lines))
	}
	f := strings.Fields(lines[0])
	switch {
	case len(f) == 2 && f[0] == "clean" && validOID(f[1], rc.StartHead):
		if f[1] != rc.StartTree {
			return snapshot{}, fmt.Errorf("the place called %s clean, which is not the start tree", f[1])
		}
		return snapshot{Clean: true, Tree: f[1], Commit: rc.StartHead}, nil
	case len(f) == 3 && f[0] == "commit" && validOID(f[1], rc.StartHead) && validOID(f[2], rc.StartHead):
		return snapshot{Tree: f[1], Commit: f[2]}, nil
	}
	return snapshot{}, fmt.Errorf("the script printed %q, not a tree and a commit", lines[0])
}

// validOID is whether s is a full object name in lower-case hex: 40 digits, or
// 64 in a repository that hashes with SHA-256, and as long as like when like is
// not empty.
func validOID(s, like string) bool {
	if len(s) != 40 && len(s) != 64 || like != "" && len(s) != len(like) {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}
