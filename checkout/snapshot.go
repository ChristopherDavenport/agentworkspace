package checkout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

// snapshotTimeout ends one snapshot call in the place. The tree and the commit
// are written by one call and the bundle streamed by another.
const snapshotTimeout = 10 * time.Minute

// snapshotRefPrefix is where the bundle step holds the snapshot commit while the
// bundle is made: git bundle needs a ref, and takes no bare oid. The ref is
// removed again, also when the step fails, and the bundle lists it as a detached
// head, which an intake accepts.
const snapshotRefPrefix = "refs/workspace-detached/snapshot-"

// nameFuncs is the shell function that names a work tree: name_tree DIR N PATH OID...
// sets t_tree to the tree of DIR's working tree over the tracked files and the
// untracked files that the ignore rules decide, and leaves DIR's own index, refs and
// work tree as they were. The rules are the tracked .gitignore files' (read from the
// work tree, per directory) and the text on the script's standard input, which the
// maker recorded when it made the place: the place's own .git/info/exclude and the
// person's global excludes are never read, so a place cannot hide a file by editing
// them. The temporary index starts from HEAD (which clears any assume-unchanged or
// skip-worktree flag), takes the tracked files as git add -u does (edits and
// deletions), then the untracked files, then sets the N gitlinks. An untracked
// nested repository is listed with a trailing slash and left out, as a name for a
// tree has no gitlink the maker did not start with. The list of untracked paths is
// made with noclobber, so a file or link left at its name fails the script.
const nameFuncs = `# list_untracked DIR: the untracked files of DIR that its .gitignore files and the
# rules on standard input leave, NUL separated. The rules are passed as -x patterns,
# not read from a file: git reads an exclude file by its size, which a pipe has none
# of, and a file the script made is one the place could race. Blank and comment lines
# are dropped and trailing spaces trimmed, as git does reading a file. A -x pattern
# ranks above the tracked .gitignore files', so a "!" there cannot undo a recorded rule.
list_untracked() {
	lu_dir=$1
	set --
	while IFS= read -r lu_l || [ -n "$lu_l" ]; do
		lu_l=${lu_l%"${lu_l##*[! ]}"}
		case $lu_l in
		'' | '#'*) continue ;;
		esac
		set -- "$@" -x "$lu_l"
	done
	g -C "$lu_dir" ls-files -o -z --exclude-per-directory=.gitignore "$@"
}

# name_tree DIR N PATH OID...: the exclude text is on standard input.
name_tree() {
	t_dir=$1 t_n=$2
	shift 2
	t_gd=$(g -C "$t_dir" rev-parse --absolute-git-dir) || return 1
	t_idx=$t_gd/agentworkspace-name.index
	t_list=$t_gd/agentworkspace-name.list
	rm -f "$t_idx" "$t_idx.lock" "$t_list"
	GIT_INDEX_FILE=$t_idx
	export GIT_INDEX_FILE
	t_ok=0
	if g -C "$t_dir" read-tree HEAD && g -C "$t_dir" add -u &&
		( set -C; list_untracked "$t_dir" > "$t_list" ) &&
		g -C "$t_dir" update-index --add -z --stdin < "$t_list"; then
		t_ok=1
		while [ "$t_n" -gt 0 ]; do
			if ! g -C "$t_dir" update-index --add --cacheinfo 160000 "$2" "$1"; then
				t_ok=0
				break
			fi
			shift 2
			t_n=$((t_n - 1))
		done
	fi
	t_tree=
	if [ "$t_ok" -eq 1 ]; then
		t_tree=$(g -C "$t_dir" write-tree) || t_ok=0
	fi
	rm -f "$t_idx" "$t_idx.lock" "$t_list"
	unset GIT_INDEX_FILE
	[ "$t_ok" -eq 1 ]
}

`

// snapshotScript is the snapshot script that names the tree with the shell function
// tree.
func snapshotScript(funcs, tree string) string {
	return hostGit + `nl='
'
` + funcs + `dir=$1 start_tree=$2
n=$3
shift 3
if ! ` + tree + ` "$dir" "$n" "$@"; then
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
}

// SnapshotScript writes, in one repository of a running place, the tree of its
// work as a commit would record it (CommitScript's temporary index, add -A and
// gitlinks), without touching the place's own index, HEAD, refs, stash or
// work tree. When that tree is the start tree it prints "clean <tree>". Else it
// writes a commit of the tree with HEAD as its parent, as the repository's
// identity or agentworkspace's with a fixed date, and prints
// "commit <tree> <commit>". The commit is an object with no ref. Its arguments
// are SnapshotArgs. Hooks never run. It reads the place's own ignore rules, so it
// serves a place made before trees had names; NamedSnapshotScript is the same with
// the recorded rules.
var SnapshotScript = snapshotScript(treeFuncs, "tree_of")

// NamedSnapshotScript is SnapshotScript over the tree's name (nameFuncs): the
// ignore rules are the tracked .gitignore files' and the text the maker recorded
// at make, which is its standard input. The tree it prints is the tree's name.
var NamedSnapshotScript = snapshotScript(nameFuncs, "name_tree")

// TreeScript prints "tree <oid>" for the tree of one repository of a running place,
// by nameFuncs, with no commit and no bundle. Its arguments are SnapshotArgs without
// the start tree (the directory, the number of gitlinks, then each gitlink's path
// and commit); the recorded exclude text is its standard input.
var TreeScript = hostGit + `nl='
'
` + nameFuncs + `dir=$1
n=$2
shift 2
if ! name_tree "$dir" "$n" "$@"; then
	echo "git could not write the tree of $dir" >&2
	exit 1
fi
printf 'tree %s\n' "$t_tree"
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
	// Tree is the work's tree. It is the tree's name (see NamedSnapshotScript) when
	// Named is set.
	Tree string
	// Named is whether Tree was made by the naming script, from the ignore rules the
	// maker recorded, and so is the tree's name.
	Named bool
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
	// A place that recorded its ignore rules at make is named by them; one made
	// before that is snapshotted by its own, and its tree has no name.
	script, named := SnapshotScript, rc.Excludes != nil
	var stdin io.Reader
	if named {
		script, stdin = NamedSnapshotScript, strings.NewReader(*rc.Excludes)
	}
	argv := append([]string{"/bin/sh", "-c", script, "sh"}, SnapshotArgs(repo)...)
	out, _, exit, err := ex.Exec(sctx, argv, nil, "", stdin)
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
	snap.Named = named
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

// Tree names the tree of the running place from now, one tree for each repository,
// by TreeScript: the tree oid over the tracked files and the untracked files that the
// tracked .gitignore files and the ignore rules recorded at make do not exclude, never
// the place's own info/exclude. It is a read: no snapshot is kept, no bundle made,
// no ref written. The place must be a running clone-mode place made with recorded
// rules; one made before is ErrNotDerivable. Past DockerOptions.TreeTimeout the
// error wraps ErrTreeTooLarge.
func (m *DockerMaker) Tree(ctx context.Context, from string) ([]agentworkspace.RepoTree, error) {
	if !placeIDPattern.MatchString(from) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", from)
	}
	release, err := m.takeTurn(ctx, from)
	if err != nil {
		return nil, err
	}
	defer release()
	lp, mf, err := m.place(ctx, from)
	if err != nil {
		return nil, err
	}
	switch {
	case !mf.Made:
		return nil, notDerivable("the place's Make did not finish")
	case mf.Mode == rwModeName:
		return nil, notDerivable("the place is in rw mode, which has no tree name")
	case mf.Returning || mf.Rerun || mf.Abandoning || mf.Abandoned || mf.Ended || lp.c == nil || lp.ended:
		return nil, notDerivable("the place is not running")
	}
	for _, rc := range mf.Repos {
		if rc.Excludes == nil {
			return nil, notDerivable("the place was made before trees had names: it recorded no ignore rules")
		}
	}
	tctx, cancel := context.WithTimeout(ctx, m.o.TreeTimeout)
	defer cancel()
	var out []agentworkspace.RepoTree
	for _, rc := range mf.Repos {
		tree, err := m.nameTree(tctx, lp, rc)
		if err != nil {
			if ctx.Err() == nil && errors.Is(tctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: naming %s took longer than %v", agentworkspace.ErrTreeTooLarge, rc.Path, m.o.TreeTimeout)
			}
			return nil, err
		}
		if ctx.Err() == nil && errors.Is(tctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: naming %s took longer than %v", agentworkspace.ErrTreeTooLarge, rc.Path, m.o.TreeTimeout)
		}
		out = append(out, agentworkspace.RepoTree{Path: relTo(mf.Location, rc.Path), Tree: tree})
	}
	return out, nil
}

// nameTree runs TreeScript in the place over the repository rc and returns the tree
// it names, checked to be an object name.
func (m *DockerMaker) nameTree(ctx context.Context, ex placeExec, rc ManifestRepo) (string, error) {
	args := SnapshotArgs(CommitRepo{Dir: rc.Path, Gitlinks: rc.Gitlinks})
	argv := append([]string{"/bin/sh", "-c", TreeScript, "sh", args[0]}, args[2:]...)
	out, _, exit, err := ex.Exec(ctx, argv, nil, "", strings.NewReader(*rc.Excludes))
	if err != nil {
		return "", fmt.Errorf("checkout: name the tree of %s: %w", rc.Path, err)
	}
	if exit != 0 {
		return "", fmt.Errorf("checkout: name the tree of %s: the script exited %d", rc.Path, exit)
	}
	if outputCut(out) {
		return "", fmt.Errorf("checkout: name the tree of %s: %w", rc.Path, errOutputCut)
	}
	line := strings.TrimSuffix(string(out), "\n")
	oid, ok := strings.CutPrefix(line, "tree ")
	if !ok || !validOID(oid, rc.StartHead) {
		return "", fmt.Errorf("checkout: name the tree of %s: the script printed %q, not a tree", rc.Path, line)
	}
	return oid, nil
}

// The docker maker is a TreeNamer.
var _ agentworkspace.TreeNamer = (*DockerMaker)(nil)
