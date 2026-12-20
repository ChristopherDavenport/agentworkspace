package checkout

// The pack scripts run inside a place, whose image holds sh and git and no
// other program the scripts need. Each is a POSIX sh script that the caller
// runs as /bin/sh -c <script> sh <args...> through the container's Exec, so
// each argument reaches the script as a positional parameter, never as text of
// the script, and the shell is the image's own, not one a PATH names. Each
// script sets its PATH first (placePath), so the programs it runs are the
// image's own too. They are the in-place steps of Return: the kill and the
// commit of what the agent left (step A), and the bundle of the refs that moved
// (step B). The design is docs/checkout.md, Return.

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
)

// ErrKillIncomplete is the error for a kill that left processes running after
// its passes: the place cannot be packed while they can still write.
var ErrKillIncomplete = errors.New("checkout: processes remain in the place after the kill")

// killIncomplete is the exit status KillScript gives when processes remain
// after its passes.
const killIncomplete = 3

// fixedPATH is the search path every script in a place runs with, whatever PATH
// the place was given: the standard system directories, in the order a POSIX
// system's default path lists them.
const fixedPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// placePath is the first line of each script that runs in a place: it sets the
// PATH the script's programs are found on, so a PATH someone planted in the
// place does not decide which program a script runs.
const placePath = "PATH=" + fixedPATH + "; export PATH\n"

// hostGit is the placePath line, then the shell function every git call in the
// scripts goes through, with the same options the host's git runner carries.
const hostGit = placePath + `g() { git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c commit.gpgsign=false -c core.sshCommand= -c protocol.ext.allow=never -c core.quotePath=false -c gc.auto=0 -c maintenance.auto=false "$@"; }
`

// KillScript ends every process in the place except PID 1, the sleep process
// and the script itself, whatever state each one reports. It runs its reads on
// shell builtins and forks nothing but the kill command and, between passes,
// sleep, so a place without cat, a PATH someone planted, or a pid limit that
// fails a fork cannot make a read fail into a skip. Each pass reads a process's
// whole stat file, line by line into one value, and takes its state as the first
// field after the last ") ". A process whose directory is gone is skipped. A
// process whose directory is still there but whose stat cannot be read is live:
// it is a survivor with state U, ppid 0 and comm ?. A process counts as gone only
// when its state is Z and its task directory has exactly one entry, so a zombie
// leader with other threads is still live.
//
// Each pass first runs kill -STOP -1, which stops every process the script may
// signal, so a fork chain cannot slip between a scan and its kills, and then
// kill -CONT on the sleep process, which that stop reached. The kill command
// must be the shell's kill builtin, as production passes: a builtin signals from
// the script's own process, which kill -1 spares, so the script keeps running.
// An external kill would be the caller, and the script's own shell would be
// stopped and never continue. A kill planted on PATH is never run, since the
// shell finds its builtin of that name first.
//
// Each live process gets SIGSTOP, then SIGKILL. After the kills the script waits
// delay seconds (its fourth argument, 0.1 when empty), so a killed process has
// gone before the next scan: inside a kata VM one still reads R or D for a
// moment after SIGKILL. The wait is command -p sleep 0.1, or command -p sleep 1
// when that fails. A failed sleep only shortens the wait; the scan still decides,
// so it leaves survivors reported (exit 3), never a false clean exit 0. In dash a
// sleep that cannot be forked exits the script with status 2, so the fallback may
// not run; that is still never a false clean exit 0, since KillResult maps every
// status but 0 and 3 to an error. The scan repeats until
// no live process remains, at most 100 passes. The script exits 0 only after
// two clean passes in a row, each one begun by its own kill -STOP -1: a process
// born between gVisor's kill(-1) snapshot and the /proc listing of one pass gets
// a second chance to be seen by the next. This narrows a race under runsc, where
// kill(-1) is not atomic against fork; it does not close it. What a process that
// the race lets through can do is write the place's own files, which is all the
// pack reads. A pass that finds no live process is clean, zombies or not; a pass
// that finds a live process starts the count again. A zombie holds its pid until
// its parent reaps it, so a pass that finds only zombies waits the same delay and
// scans again, and counts in zpasses. The script exits 0 after two clean passes in
// a row, but a pass that sees a zombie exits 0 only once zpasses has reached 20,
// since a zombie cannot write: a zombie reaped in time is waited for, and one
// never reaped holds the kill for 20 passes. It exits 3 when
// processes remain after 100 passes, and first prints a
// survivor line for each one: survivor <pid> <state> <ppid> <comm>. Its arguments
// are KillArgs: the sleep pid, the proc root, the kill command and the delay.
const KillScript = hostGit + `spare=$1 proc=$2 killcmd=$3 delay=${4:-0.1}
self=$$
nl='
'
passes=0
zpasses=0
clean=0
while :; do
	"$killcmd" -STOP -1 2>/dev/null
	"$killcmd" -CONT "$spare" 2>/dev/null
	found=
	zombies=
	report=
	for d in "$proc"/[0-9]*; do
		pid=${d##*/}
		case $pid in
		1 | "$spare" | "$self") continue ;;
		esac
		stat=
		lines=0
		while IFS= read -r line || [ -n "$line" ]; do
			if [ "$lines" -eq 0 ]; then
				stat=$line
			else
				stat="$stat$nl$line"
			fi
			lines=$((lines + 1))
		done 2>/dev/null < "$d/stat"
		if [ "$lines" -eq 0 ]; then
			if [ ! -d "$d" ]; then
				continue
			fi
			state=U
			ppid=0
			comm='?'
		else
			set -- ${stat##*) }
			state=${1-}
			ppid=${2-}
			head=${stat%) *}
			comm=${head#*\(}
		fi
		tasks=0
		for t in "$d"/task/*; do
			if [ -e "$t" ]; then
				tasks=$((tasks + 1))
			fi
		done
		if [ "$state" = Z ] && [ "$tasks" -eq 1 ]; then
			zombies=1
			continue
		fi
		found="$found $pid"
		report="$report${nl}survivor $pid $state $ppid $comm"
	done
	if [ -z "$found" ]; then
		clean=$((clean + 1))
		if [ "$clean" -ge 2 ] && { [ -z "$zombies" ] || [ "$zpasses" -ge 20 ]; }; then
			exit 0
		fi
		if [ -n "$zombies" ]; then
			zpasses=$((zpasses + 1))
		fi
		command -p sleep "$delay" 2>/dev/null || command -p sleep 1 2>/dev/null
		continue
	fi
	clean=0
	if [ "$passes" -ge 100 ]; then
		printf 'checkout: processes remain after 100 passes:%s\n' "$found"
		printf '%s\n' "$report"
		exit 3
	fi
	passes=$((passes + 1))
	for pid in $found; do
		"$killcmd" -STOP "$pid" 2>/dev/null
	done
	for pid in $found; do
		"$killcmd" -KILL "$pid" 2>/dev/null
	done
	command -p sleep "$delay" 2>/dev/null || command -p sleep 1 2>/dev/null
done
`

// The places' production values for KillArgs: the process table and the kill
// command. productionKill names the shell's kill builtin, not a program:
// KillScript needs a builtin, so kill -STOP -1 spares the script's own shell.
// It must stay the builtin's bare name: a path, or a program found on PATH,
// would be run instead, and an external kill would stop the script's own shell.
const (
	productionProc = "/proc"
	productionKill = "kill"
)

// killDelay is the seconds KillScript waits after each pass's kills, before the
// next scan. A test passes 0 instead.
const killDelay = "0.1"

// KillArgs are the arguments of KillScript: the pid of the place's sleep
// process, which the script spares, then the process table's root, the command
// that signals a process, and the delay between passes, killDelay. A place
// passes productionProc and productionKill; a test passes a fake table, a fake
// kill and its own delay.
func KillArgs(sleepPID int, procRoot, killCommand string) []string {
	return []string{strconv.Itoa(sleepPID), procRoot, killCommand, killDelay}
}

// killFailure is the error for a KillScript run that exited killIncomplete. It
// wraps ErrKillIncomplete and names each survivor line the script printed, so
// the failure says what was left. A line that is not a survivor line in the
// script's form is left out.
func killFailure(out []byte) error {
	var survivors []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, " ", 5)
		if len(f) != 5 || f[0] != "survivor" || !isDigits(f[1]) || !isDigits(f[3]) || !isLetters(f[2]) {
			continue
		}
		survivors = append(survivors, line)
	}
	if len(survivors) == 0 {
		return fmt.Errorf("%w: the kill script named no survivor", ErrKillIncomplete)
	}
	return fmt.Errorf("%w: %s", ErrKillIncomplete, strings.Join(survivors, "; "))
}

// isDigits is whether s is a non-empty run of decimal digits.
func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// isLetters is whether s is a non-empty run of ASCII letters.
func isLetters(s string) bool {
	return s != "" && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") == ""
}

// KillResult maps the exit status of KillScript to an error: nil for 0,
// ErrKillIncomplete for 3, and an error naming the status for any other.
func KillResult(status int) error {
	switch status {
	case 0:
		return nil
	case killIncomplete:
		return ErrKillIncomplete
	}
	return fmt.Errorf("checkout: the kill script exited %d", status)
}

// CommitRepo is one repository of a place for CommitScript. Dir is the
// repository's path in the place. StartTree, StartHead and Gitlinks are as
// TreeOfWith and the place's start used them: StartTree is the main worktree's
// tree at the start, StartHead is the commit its HEAD named at the start, and
// Gitlinks sets each nested clone's path to the commit it was started at.
type CommitRepo struct {
	Dir       string
	StartTree string
	StartHead string
	Gitlinks  map[string]string
	// Suffix and Rules, when Suffix is not empty, make the script name the tree by the
	// rules the maker recorded (nameFuncs) instead of the place's own: Suffix is the
	// call's scratch-file suffix (treeSuffix) and Rules the recorded exclude text.
	Suffix string
	Rules  string
}

// treeFuncs are the shell functions that write a work tree's tree as a commit
// would record it: unborn_nested, add_all and tree_of, which need the nl
// variable (a newline) and the g function of hostGit. CommitScript and
// SnapshotScript share them, so a nested clone is recorded the same way in both.
const treeFuncs = `# unborn_nested DIR: prints each untracked nested repository of DIR that has no
# commit yet. git add -A refuses such a repository, so add_all leaves it out.
unborn_nested() {
	n_list=$(g -C "$1" ls-files --others --exclude-standard) || return 1
	printf '%s\n' "$n_list" | while IFS= read -r n_p; do
		case $n_p in
		*/) ;;
		*) continue ;;
		esac
		n_p=${n_p%/}
		if ! g -C "$1/$n_p" rev-parse -q --verify HEAD >/dev/null 2>&1; then
			printf '%s\n' "$n_p"
		fi
	done
}

# add_all DIR: git add -A in DIR, leaving out the unborn nested repositories.
add_all() {
	a_dir=$1
	a_list=$(unborn_nested "$a_dir") || return 1
	set -- -- .
	a_rest=$a_list
	while [ -n "$a_rest" ]; do
		a_p=${a_rest%%"$nl"*}
		if [ "$a_p" = "$a_rest" ]; then
			a_rest=
		else
			a_rest=${a_rest#*"$nl"}
		fi
		set -- "$@" ":(exclude,literal)$a_p"
	done
	g -C "$a_dir" add -A "$@"
}

# tree_of DIR N PATH OID...: sets t_tree to the tree of DIR's working tree as a
# commit would record it. The temporary index starts from HEAD, takes add_all,
# and then sets the N gitlinks. HEAD's start clears any assume-unchanged or
# skip-worktree flag, so add -A sees every change.
tree_of() {
	t_dir=$1 t_n=$2
	shift 2
	t_gd=$(g -C "$t_dir" rev-parse --absolute-git-dir) || return 1
	t_idx=$t_gd/agentworkspace-pack.index
	rm -f "$t_idx" "$t_idx.lock"
	GIT_INDEX_FILE=$t_idx
	export GIT_INDEX_FILE
	t_ok=0
	if g -C "$t_dir" read-tree HEAD && add_all "$t_dir"; then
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
	rm -f "$t_idx" "$t_idx.lock"
	unset GIT_INDEX_FILE
	[ "$t_ok" -eq 1 ]
}
`

// CommitScript commits what the agent left uncommitted in each repository's
// worktrees, and gives each detached worktree HEAD a ref. Its first argument is
// the mode, clone or rw, and any other mode is refused with exit 2. For each
// repository it lists the worktrees, the main one first, skipping a linked
// worktree that is missing or marked prunable. Each worktree's stale locks are
// cleared first. Its tree, as a commit would record it, is compared through a
// temporary index under the git directory, with the gitlinks set for the main
// worktree, so no flag such as assume-unchanged hides an edit from the
// comparison. It is clean when it equals HEAD's tree, or when HEAD is still the
// start head and it equals the start tree (the main worktree's StartTree; a
// linked worktree has no start head, and its start tree is its HEAD tree).
//
// In clone mode, a differing tree is staged, a gitlink that is new in the index
// is unstaged (a nested repository the agent made), and the rest is committed
// with the repository's identity or agentworkspace's. So a commit the agent made
// and then undone in the files is committed as the undo. In rw mode a worktree
// inside the location (the script's second argument, the person's mounted path)
// is the person's own: nothing is committed there and the real index is not
// touched, so a differing tree prints left <dir> and nothing else happens to it.
// A worktree outside the location, which the agent made in the place's own files
// and which goes with the place, is committed as clone mode commits it.
//
// An untracked nested repository with no commit yet is left out of every add,
// since git refuses to add it. A detached HEAD is pinned at the lowest
// refs/workspace-detached/<n> from 0 that is free or already names its commit,
// so a pin that names another commit is never overwritten. The script prints a
// line per worktree: committed <dir>, clean <dir> or left <dir>. A failed
// repository prints failed <dir>: <reason> and the script goes on to the next;
// it exits 4 when any repository failed. Its arguments are CommitArgs. Hooks
// never run.
const CommitScript = hostGit + `nl='
'
cr=$(printf '\r')
c_suf= c_rules= c_main=
failed_at() { printf 'failed %s: %s\n' "$1" "$2"; }

# is_detached DIR: 0 when HEAD is detached, 1 when it names a branch, 2 when git fails.
is_detached() {
	i_rc=0
	g -C "$1" symbolic-ref -q HEAD >/dev/null || i_rc=$?
	case $i_rc in
	0) return 1 ;;
	1) return 0 ;;
	*) return 2 ;;
	esac
}

` + treeFuncs + nameFuncs + `
# unstage_new_nested WT: removes from WT's index each gitlink whose path is not
# a gitlink in HEAD.
unstage_new_nested() {
	u_tab=$(printf '\t')
	u_lt=$(g -C "$1" ls-tree -r HEAD) || return 1
	u_ls=$(g -C "$1" ls-files -s) || return 1
	u_headgl=$(printf '%s\n' "$u_lt" | while IFS= read -r u_line; do
		case $u_line in
		'160000 '*) printf '%s\n' "${u_line#*"$u_tab"}" ;;
		esac
	done)
	u_new=$(printf '%s\n' "$u_ls" | while IFS= read -r u_line; do
		case $u_line in
		'160000 '*) ;;
		*) continue ;;
		esac
		u_path=${u_line#*"$u_tab"}
		case $nl$u_headgl$nl in
		*"$nl$u_path$nl"*) continue ;;
		esac
		printf '%s\n' "$u_path"
	done)
	u_rest=$u_new
	while [ -n "$u_rest" ]; do
		u_path=${u_rest%%"$nl"*}
		if [ "$u_path" = "$u_rest" ]; then
			u_rest=
		else
			u_rest=${u_rest#*"$nl"}
		fi
		g --literal-pathspecs -C "$1" rm --cached -q -- "$u_path" || return 1
	done
	return 0
}

# in_location PATH: returns 0 when PATH is the location or lies inside it.
in_location() {
	case $1 in
	"$m_loc" | "$m_loc"/*) return 0 ;;
	esac
	return 1
}

# say_clean prints the clean line and, for a main worktree named by the recorded
# rules, the tree it computed for it (t_tree), so a return knows which files the
# clean worktree is, whether it equals HEAD's tree or the start tree.
say_clean() {
	printf 'clean %s\n' "$w_wt"
	if [ -n "$c_suf" ] && [ "$w_wt" = "$c_main" ]; then
		printf 'tree %s %s\n' "$t_tree" "$w_wt"
	fi
}

# commit_wt REPO WT START HEAD N PATH OID...: commits what WT left uncommitted.
# WT is clean when its tree is HEAD's tree, or when HEAD is still HEAD (the start
# head) and its tree is START; HEAD is "" for a linked worktree, which has no
# start head. In rw mode a worktree inside the location is the person's, and a
# tree that is neither clean case is left there, and nothing is committed or
# staged. A worktree outside the location is committed as clone mode commits it,
# since the place's own files do not outlive it. It prints committed, clean or
# left for WT, and a tree line after a main worktree's clean line.
commit_wt() {
	w_repo=$1 w_wt=$2 w_start=$3 w_head=$4 w_n=$5
	shift 5
	# A repository the maker recorded rules for is named by them, its main worktree
	# alone; a linked worktree, and a place made before, by the place's own rules.
	if [ -n "$c_suf" ] && [ "$w_wt" = "$c_main" ]; then
		w_tree_ok=0
		name_tree "$w_wt" "$c_suf" "$c_rules" "$w_n" "$@" || w_tree_ok=1
	else
		w_tree_ok=0
		tree_of "$w_wt" "$w_n" "$@" || w_tree_ok=1
	fi
	if [ "$w_tree_ok" -ne 0 ]; then
		failed_at "$w_repo" "git could not write the tree of $w_wt"
		return 1
	fi
	if ! w_cur=$(g -C "$w_wt" rev-parse --verify -q HEAD); then
		failed_at "$w_repo" "git could not read the HEAD of $w_wt"
		return 1
	fi
	if ! w_htree=$(g -C "$w_wt" rev-parse 'HEAD^{tree}'); then
		failed_at "$w_repo" "git could not read the HEAD tree of $w_wt"
		return 1
	fi
	if [ "$t_tree" = "$w_htree" ]; then
		say_clean
		return 0
	fi
	if [ "$t_tree" = "$w_start" ] && [ -n "$w_head" ] && [ "$w_cur" = "$w_head" ]; then
		say_clean
		return 0
	fi
	# rw mode, inside the location: the worktree is the person's own and keeps what
	# it has. Nothing is committed, and the real index, which the person may have
	# staged, is not read or changed.
	if [ "$m_mode" = rw ] && in_location "$w_wt"; then
		printf 'left %s\n' "$w_wt"
		return 0
	fi
	# The index is loaded from the tree the temporary index wrote, which is what
	# a commit records. add -A on the real index would skip a file flagged
	# assume-unchanged, so the edit would read as clean.
	if ! g -C "$w_wt" read-tree "$t_tree"; then
		failed_at "$w_repo" "git could not stage $w_wt"
		return 1
	fi
	if ! unstage_new_nested "$w_wt"; then
		failed_at "$w_repo" "git could not unstage a new nested repository in $w_wt"
		return 1
	fi
	w_rc=0
	g -C "$w_wt" diff --cached --quiet || w_rc=$?
	case $w_rc in
	0)
		say_clean
		return 0
		;;
	1) ;;
	*)
		failed_at "$w_repo" "git could not compare the index of $w_wt with HEAD"
		return 1
		;;
	esac
	w_name=$(g -C "$w_wt" config user.name) || w_name=agentworkspace
	w_mail=$(g -C "$w_wt" config user.email) || w_mail=agentworkspace@localhost
	if ! g -C "$w_wt" -c "user.name=$w_name" -c "user.email=$w_mail" commit --no-verify -q -m "agentworkspace: work left uncommitted"; then
		failed_at "$w_repo" "git could not commit $w_wt"
		return 1
	fi
	printf 'committed %s\n' "$w_wt"
	return 0
}

# pin_oid DIR OID REPO: points the lowest refs/workspace-detached/<n> that is free
# or already names OID at OID. A pin that names another commit is never
# overwritten. A failure is recorded for REPO.
pin_oid() {
	p_n=0
	while :; do
		p_rc=0
		p_cur=$(g -C "$1" rev-parse -q --verify "refs/workspace-detached/$p_n") || p_rc=$?
		case $p_rc in
		0)
			if [ "$p_cur" = "$2" ]; then
				break
			fi
			p_n=$((p_n + 1))
			;;
		1) break ;;
		*)
			failed_at "$3" "git could not read refs/workspace-detached/$p_n of $1"
			return 1
			;;
		esac
	done
	if ! g -C "$1" update-ref "refs/workspace-detached/$p_n" "$2"; then
		failed_at "$3" "git could not pin the detached HEAD of $1"
		return 1
	fi
	return 0
}

# pin_detached WT REPO: when WT's HEAD is detached, pins it with pin_oid.
pin_detached() {
	p_rc=0
	is_detached "$1" || p_rc=$?
	case $p_rc in
	0) ;;
	1) return 0 ;;
	*)
		failed_at "$2" "git could not read the HEAD of $1"
		return 1
		;;
	esac
	if ! p_head=$(g -C "$1" rev-parse HEAD); then
		failed_at "$2" "git could not read the HEAD of $1"
		return 1
	fi
	pin_oid "$1" "$p_head" "$2"
}

# lost_worktrees DIR: for each linked worktree of DIR that is missing or marked
# prunable, prints lost <path>. A detached one's recorded HEAD is pinned with
# pin_oid first, so step B bundles the commits it had; its uncommitted work is
# lost. It returns 1 when git cannot list the worktrees or a pin fails.
lost_worktrees() {
	k_repo=$1 k_bad=0 k_n=0 k_cur= k_head= k_det=0 k_prune=0
	if ! k_list=$(g -C "$k_repo" worktree list --porcelain); then
		failed_at "$k_repo" "git could not list the worktrees"
		return 1
	fi
	k_flush() {
		if [ -n "$k_cur" ] && [ "$k_n" -gt 0 ] && { [ "$k_prune" -eq 1 ] || [ ! -e "$k_cur" ]; }; then
			printf 'lost %s\n' "$k_cur"
			if [ "$k_det" -eq 1 ] && ! pin_oid "$k_repo" "$k_head" "$k_repo"; then
				k_bad=1
			fi
		fi
		if [ -n "$k_cur" ]; then
			k_n=$((k_n + 1))
		fi
		k_cur= k_head= k_det=0 k_prune=0
	}
	while IFS= read -r k_line || [ -n "$k_line" ]; do
		case $k_line in
		'') k_flush ;;
		worktree\ *) k_cur=${k_line#worktree } ;;
		HEAD\ *) k_head=${k_line#HEAD } ;;
		detached) k_det=1 ;;
		prunable*) k_prune=1 ;;
		esac
	done <<K_LIST
$k_list
K_LIST
	k_flush
	return "$k_bad"
}

# linked_worktrees DIR: prints the linked worktrees of DIR, one path a line.
# The main worktree is left out, as is a linked one that is missing or marked
# prunable (lost_worktrees names those).
linked_worktrees() {
	l_list=$(g -C "$1" worktree list --porcelain) || return 1
	printf '%s\n' "$l_list" | {
		l_n=0 l_cur= l_prune=0
		l_flush() {
			if [ -n "$l_cur" ]; then
				if [ "$l_n" -gt 0 ] && [ "$l_prune" -eq 0 ] && [ -e "$l_cur" ]; then
					printf '%s\n' "$l_cur"
				fi
				l_n=$((l_n + 1))
			fi
			l_cur= l_prune=0
		}
		while IFS= read -r l_line; do
			case $l_line in
			'') l_flush ;;
			worktree\ *) l_cur=${l_line#worktree } ;;
			prunable*) l_prune=1 ;;
			esac
		done
		l_flush
	}
}

# lock_walk DIR: removes each *.lock file under DIR, the sh loop over globs that
# stands in for find where find is missing. It goes into subdirectories, not
# through links.
lock_walk() {
	for lw_f in "$1"/* "$1"/.[!.]*; do
		if [ -d "$lw_f" ] && [ ! -L "$lw_f" ]; then
			lock_walk "$lw_f"
			continue
		fi
		case $lw_f in
		*.lock)
			if [ -f "$lw_f" ] && [ ! -L "$lw_f" ]; then
				rm -f "$lw_f"
			fi
			;;
		esac
	done
}

# clear_lock_dir GITDIR: removes the stale locks of one git directory: its
# index.lock, HEAD.lock, packed-refs.lock and the lock of tree_of's temporary
# index, and each *.lock under refs/.
clear_lock_dir() {
	c_gd=$1
	rm -f "$c_gd/index.lock" "$c_gd/HEAD.lock" "$c_gd/packed-refs.lock" "$c_gd/agentworkspace-pack.index.lock"
	if command -v find >/dev/null 2>&1; then
		find "$c_gd/refs" -name '*.lock' -type f -exec rm -f {} + 2>/dev/null
		return 0
	fi
	lock_walk "$c_gd/refs"
}

# clear_locks DIR: removes the stale locks of the git directory of the worktree
# DIR and of the common directory it shares with the repository. It returns 1
# when git cannot name the directories.
clear_locks() {
	l_gd=$(g -C "$1" rev-parse --absolute-git-dir) || return 1
	l_common=$(g -C "$1" rev-parse --git-common-dir) || return 1
	case $l_common in
	/*) ;;
	*) l_common=$1/$l_common ;;
	esac
	clear_lock_dir "$l_gd"
	clear_lock_dir "$l_common"
	return 0
}

# commit_one REPO WT START HEAD N PATH OID...: clears the stale locks of worktree
# WT, commits its work and pins its detached HEAD. The locks go first, since the
# kill that ran before this script left no process that holds them. A failure
# is recorded for REPO and returns 1, so the caller goes on with the next
# worktree.
commit_one() {
	o_repo=$1 o_wt=$2 o_start=$3 o_head=$4 o_n=$5
	shift 5
	if ! clear_locks "$o_wt"; then
		failed_at "$o_repo" "git could not read the git directory of $o_wt"
		return 1
	fi
	commit_wt "$o_repo" "$o_wt" "$o_start" "$o_head" "$o_n" "$@" || return 1
	pin_detached "$o_wt" "$o_repo"
}

# commit_repo DIR START HEAD N PATH OID...: commits the work of the main worktree
# and of each linked worktree of DIR, then pins their detached heads. A failed
# worktree is recorded and the others still go on, so one broken worktree does
# not keep the rest of the work from being committed. It returns 1 when any
# worktree failed.
commit_repo() {
	r_dir=$1 r_start=$2 r_head=$3 r_n=$4
	shift 4
	r_bad=0
	if ! r_wts=$(linked_worktrees "$r_dir"); then
		failed_at "$r_dir" "git could not list the worktrees"
		return 1
	fi
	commit_one "$r_dir" "$r_dir" "$r_start" "$r_head" "$r_n" "$@" || r_bad=1
	r_rest=$r_wts
	while [ -n "$r_rest" ]; do
		r_wt=${r_rest%%"$nl"*}
		if [ "$r_wt" = "$r_rest" ]; then
			r_rest=
		else
			r_rest=${r_rest#*"$nl"}
		fi
		if ! r_wt_start=$(g -C "$r_wt" rev-parse 'HEAD^{tree}'); then
			failed_at "$r_dir" "git could not read the HEAD tree of $r_wt"
			r_bad=1
			continue
		fi
		commit_one "$r_dir" "$r_wt" "$r_wt_start" "" 0 || r_bad=1
	done
	lost_worktrees "$r_dir" || r_bad=1
	return "$r_bad"
}

m_mode=$1 m_loc=$2
shift 2
case $m_mode in
clone) ;;
rw) [ -n "$m_loc" ] || exit 2 ;;
*) exit 2 ;;
esac
m_count=$1
shift
m_bad=0
while [ "$m_count" -gt 0 ]; do
	m_dir=$1 m_start=$2 m_head=$3 m_suf=$4 m_rules=$5 m_n=$6
	shift 6
	c_suf=$m_suf c_rules=$m_rules c_main=$m_dir
	commit_repo "$m_dir" "$m_start" "$m_head" "$m_n" "$@" || m_bad=1
	shift $((2 * m_n))
	m_count=$((m_count - 1))
done
if [ "$m_bad" -ne 0 ]; then
	exit 4
fi
exit 0
`

// CommitArgs are the arguments of CommitScript for repos: the mode (rw when rw,
// else clone), the location (the person's mounted path, which rw mode needs and
// clone mode ignores), the count, then for each repository its directory, its
// start tree, its start head (empty when it had none), the suffix and the recorded
// rules (empty to use the place's own), the number of its gitlinks, and each
// gitlink's path and commit, in path order.
func CommitArgs(rw bool, location string, repos []CommitRepo) []string {
	mode := "clone"
	if rw {
		mode = "rw"
	}
	args := []string{mode, location, strconv.Itoa(len(repos))}
	for _, r := range repos {
		paths := slices.Sorted(maps.Keys(r.Gitlinks))
		args = append(args, r.Dir, r.StartTree, r.StartHead, r.Suffix, r.Rules, strconv.Itoa(len(paths)))
		for _, p := range paths {
			args = append(args, p, r.Gitlinks[p])
		}
	}
	return args
}

// CommitLine is one line of CommitScript's output. State is "committed",
// "tree" (the line after a clean main worktree's, with the tree computed for it),
// "clean", "left" (rw mode: a worktree inside the location whose tree differs
// from HEAD's and is kept as it is), "lost" (a linked worktree that is gone; Dir
// is its path) or "failed".
// Dir is the worktree's path, or the repository's for a failure, and Reason says
// why a repository failed.
type CommitLine struct {
	State  string
	Dir    string
	Reason string
	// Tree is the oid a "tree" line gives: the tree the script computed for the
	// main worktree Dir, under the rules the maker recorded, which it found clean.
	// It follows that worktree's "clean" line and is empty for every other state.
	Tree string
}

// ParseCommitOutput reads the lines CommitScript printed. A failure's
// directory ends at the first ": ", so a directory that holds ": " is
// ambiguous. A line it does not recognise is an error, and so is a cut output
// (errOutputCut).
func ParseCommitOutput(out []byte) ([]CommitLine, error) {
	if outputCut(out) {
		return nil, errOutputCut
	}
	var lines []CommitLine
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		state, rest, _ := strings.Cut(line, " ")
		switch state {
		case "committed", "clean", "left", "lost":
			if rest == "" {
				return nil, fmt.Errorf("checkout: commit output line %q names no directory", line)
			}
			lines = append(lines, CommitLine{State: state, Dir: rest})
		case "tree":
			oid, dir, ok := strings.Cut(rest, " ")
			if !ok || dir == "" || !validOID(oid, "") {
				return nil, fmt.Errorf("checkout: commit output line %q is not a tree line", line)
			}
			lines = append(lines, CommitLine{State: state, Dir: dir, Tree: oid})
		case "failed":
			dir, reason, ok := strings.Cut(rest, ": ")
			if !ok {
				return nil, fmt.Errorf("checkout: commit output line %q has no reason", line)
			}
			lines = append(lines, CommitLine{State: state, Dir: dir, Reason: reason})
		default:
			return nil, fmt.Errorf("checkout: commit output line %q is not a commit line", line)
		}
	}
	return lines, nil
}

// RefsScript prints each branch, each detached-HEAD ref and each temporary stash
// ref StashScript made (refs/agentworkspace-stash/) of the repository its
// argument names, as <oid> <refname> a line.
const RefsScript = hostGit + `dir=$1
g -C "$dir" for-each-ref --format='%(objectname) %(refname)' refs/heads/ refs/workspace-detached/ refs/agentworkspace-stash/
`

// RefsArgs are the arguments of RefsScript: the repository's directory.
func RefsArgs(dir string) []string {
	return []string{dir}
}

// stashRefPrefix is the namespace of the temporary refs StashScript points each
// stash at: refs/agentworkspace-stash/<n>, n the stash's index in the stash list.
const stashRefPrefix = "refs/agentworkspace-stash/"

// StashScript points each stash of the repository its argument names at a
// temporary ref, refs/agentworkspace-stash/<n>, where n is the stash's index in
// the stash list (stash@{n}, newest first), so the pack can bundle them. The list
// is read from refs/stash's reflog; a refs/stash with no reflog is one stash, its
// tip. refs/stash itself is not changed. Each run first deletes the temporary
// refs an earlier run made, so they name only the stashes there are now. It
// prints stashes <count> <dir> once, and exits 0. Its arguments are StashArgs.
const StashScript = hostGit + `dir=$1
old=$(g -C "$dir" for-each-ref --format='%(refname)' refs/agentworkspace-stash/) || exit 1
while IFS= read -r s_ref; do
	if [ -n "$s_ref" ]; then
		g -C "$dir" update-ref -d "$s_ref" || exit 1
	fi
done <<S_OLD
$old
S_OLD
s_rc=0
s_top=$(g -C "$dir" rev-parse -q --verify refs/stash) || s_rc=$?
case $s_rc in
0) ;;
1)
	printf 'stashes 0 %s\n' "$dir"
	exit 0
	;;
*) exit 1 ;;
esac
s_list=$(g -C "$dir" reflog show --format=%H refs/stash) || exit 1
if [ -z "$s_list" ]; then
	s_list=$s_top
fi
s_n=0
while IFS= read -r s_oid; do
	if [ -n "$s_oid" ]; then
		g -C "$dir" update-ref "refs/agentworkspace-stash/$s_n" "$s_oid" || exit 1
		s_n=$((s_n + 1))
	fi
done <<S_LIST
$s_list
S_LIST
printf 'stashes %s %s\n' "$s_n" "$dir"
exit 0
`

// StashArgs are the arguments of StashScript: the repository's directory.
func StashArgs(dir string) []string {
	return []string{dir}
}

// ParseStash reads the line StashScript printed for dir: the repository's stash
// count. The output must hold exactly one stashes line, naming dir. A line of
// another form, a second line, or a cut output is an error (errOutputCut).
func ParseStash(out []byte, dir string) (int, error) {
	if outputCut(out) {
		return 0, errOutputCut
	}
	count, seen := 0, false
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		rest, ok := strings.CutPrefix(line, "stashes ")
		if !ok {
			return 0, fmt.Errorf("checkout: stash output line %q is not a stashes line", line)
		}
		num, named, ok := strings.Cut(rest, " ")
		if !ok || named != dir {
			return 0, fmt.Errorf("checkout: stash output line %q does not name %s", line, dir)
		}
		n, err := statusCount(num)
		if err != nil {
			return 0, fmt.Errorf("checkout: stash output line %q: %w", line, err)
		}
		if seen {
			return 0, fmt.Errorf("checkout: stash output names %s twice", dir)
		}
		seen, count = true, n
	}
	if !seen {
		return 0, fmt.Errorf("checkout: stash output names no stash count for %s", dir)
	}
	return count, nil
}

// MovedRefs is what a repository brings back: the refs in current that are
// new, or whose oid differs from start, sorted by name. A ref that was in
// start and is gone from current is not moved.
func MovedRefs(current map[string]string, start map[string]string) []string {
	var moved []string
	for name, oid := range current {
		if old, ok := start[name]; !ok || old != oid {
			moved = append(moved, name)
		}
	}
	slices.Sort(moved)
	return moved
}

// BundleScript writes a bundle of the refs and ^<oid> lines it reads from its
// standard input, of the repository its argument names, to its standard
// output. Its arguments are BundleArgs.
const BundleScript = hostGit + `dir=$1
g -C "$dir" bundle create - --stdin
`

// BundleArgs are the arguments of BundleScript: the repository's directory.
func BundleArgs(dir string) []string {
	return []string{dir}
}

// BundleInput is the standard input of BundleScript: each moved ref's name,
// then ^<oid> for each start oid, each oid once, in the order given.
func BundleInput(moved []string, startOids []string) []byte {
	var b strings.Builder
	for _, ref := range moved {
		b.WriteString(ref)
		b.WriteByte('\n')
	}
	seen := map[string]bool{}
	for _, oid := range startOids {
		if seen[oid] {
			continue
		}
		seen[oid] = true
		b.WriteString("^" + oid + "\n")
	}
	return []byte(b.String())
}

// BeyondScript prints, for each ref its arguments name after the start oids,
// how many commits the ref has past them: a line of <count> <ref>. A ref whose
// count is 0 has nothing to land. Its arguments are BeyondArgs.
const BeyondScript = hostGit + `dir=$1
n=$2
shift 2
starts=
i=0
while [ "$i" -lt "$n" ]; do
	starts="$starts $1"
	shift
	i=$((i + 1))
done
for ref do
	count=$(g -C "$dir" rev-list --count "$ref" --not $starts) || exit 1
	printf '%s %s\n' "$count" "$ref"
done
`

// BeyondArgs are the arguments of BeyondScript: the repository's directory, the
// number of start oids, the start oids, then the refs to count.
func BeyondArgs(dir string, startOids, refs []string) []string {
	args := []string{dir, strconv.Itoa(len(startOids))}
	args = append(args, startOids...)
	return append(args, refs...)
}

// ParseBeyond reads the lines BeyondScript printed: each ref's name with its
// count of commits past the start. A line that is not that form is an error, and
// so is a cut output (errOutputCut).
func ParseBeyond(out []byte) (map[string]int, error) {
	if outputCut(out) {
		return nil, errOutputCut
	}
	counts := map[string]int{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		num, ref, ok := strings.Cut(line, " ")
		n, err := strconv.Atoi(num)
		if !ok || err != nil || n < 0 || ref == "" {
			return nil, fmt.Errorf("checkout: beyond output line %q is not a count and a ref", line)
		}
		counts[ref] = n
	}
	return counts, nil
}

// errOutputCut is the error for a script's output that container.Exec cut at its
// limit: the lines past the cut are not in it, so what it says is short. Every
// script's parser refuses such output with it.
var errOutputCut = errors.New("the output was cut")

// ParseRefs reads the lines RefsScript printed: each ref's name with the object
// it names. A line whose oid is not a full object name is skipped, with no
// error. A line that has a full oid but no ref name is an error, and so is a
// cut output (errOutputCut).
func ParseRefs(out []byte) (map[string]string, error) {
	refs := map[string]string{}
	if outputCut(out) {
		return nil, errOutputCut
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		oid, ref, ok := strings.Cut(line, " ")
		if !isOID(oid) {
			continue
		}
		if !ok || ref == "" {
			return nil, fmt.Errorf("checkout: refs output line %q is not an oid and a ref", line)
		}
		refs[ref] = oid
	}
	return refs, nil
}

// outputCut is whether out holds the marker container.Exec ends a stream with
// when it cut the stream at its limit: a line of isCutMarker's form. Every
// script's parser checks it first, so one helper finds the marker for all.
func outputCut(out []byte) bool {
	for _, line := range strings.Split(string(out), "\n") {
		if isCutMarker(line) {
			return true
		}
	}
	return false
}

// isCutMarker is whether line is the marker container.Exec ends a stream with
// when it cut the stream at its limit: "[output cut at N bytes]".
func isCutMarker(line string) bool {
	return strings.HasPrefix(line, "[output cut at ") && strings.HasSuffix(line, " bytes]")
}

// isOID is whether s is a full object name: exactly 40 lowercase hex digits.
func isOID(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

// StatusScript prints a status line for each repository its arguments name, in
// the order given:
//
//	status <head oid or -> <branch or -> <dirty count> <ahead count> <dir>
//
// The head is "-" when HEAD does not name a commit, and the branch is "-" when
// HEAD is detached. The dirty count is the number of lines git status prints,
// each a changed or untracked path, counted in sh. The ahead count is the
// commits HEAD has past the repository's start commits. A repository git cannot
// read prints failed <dir> instead, and the script goes on to the next. The
// status runs without optional locks, so it never takes the index lock from
// the agent's own git. Its arguments are StatusArgs. It exits 0 once every
// repository has a line.
const StatusScript = hostGit + `set -f
nl='
'

# status_repo DIR STARTS: prints the status line of the repository DIR, or
# returns 1 when git cannot read its status or its ahead count. STARTS is its
# start commits, space separated.
status_repo() {
	r_dir=$1 r_starts=$2
	r_head=$(g -C "$r_dir" rev-parse -q --verify HEAD 2>/dev/null) || r_head=-
	r_branch=$(g -C "$r_dir" symbolic-ref -q --short HEAD 2>/dev/null) || r_branch=-
	r_st=$(g -C "$r_dir" --no-optional-locks status --porcelain=v1) || return 1
	r_dirty=0
	r_rest=$r_st
	while [ -n "$r_rest" ]; do
		r_dirty=$((r_dirty + 1))
		case $r_rest in
		*"$nl"*) r_rest=${r_rest#*"$nl"} ;;
		*) r_rest= ;;
		esac
	done
	r_ahead=$(g -C "$r_dir" rev-list --count HEAD --not $r_starts) || return 1
	printf 'status %s %s %s %s %s\n' "$r_head" "$r_branch" "$r_dirty" "$r_ahead" "$r_dir"
}

count=$1
shift
while [ "$count" -gt 0 ]; do
	s_dir=$1 s_n=$2
	shift 2
	s_starts=
	s_i=0
	while [ "$s_i" -lt "$s_n" ]; do
		s_starts="$s_starts $1"
		shift
		s_i=$((s_i + 1))
	done
	if ! status_repo "$s_dir" "$s_starts"; then
		printf 'failed %s\n' "$s_dir"
	fi
	count=$((count - 1))
done
exit 0
`

// StatusRepo is one repository of a place for StatusScript. Dir is the
// repository's path in the place. Starts are the commits its ahead count is
// measured from: its start head and the values of its start refs.
type StatusRepo struct {
	Dir    string
	Starts []string
}

// StatusArgs are the arguments of StatusScript for repos: the count, then for
// each repository its directory, the number of its starts and the starts.
func StatusArgs(repos []StatusRepo) []string {
	args := []string{strconv.Itoa(len(repos))}
	for _, r := range repos {
		args = append(args, r.Dir, strconv.Itoa(len(r.Starts)))
		args = append(args, r.Starts...)
	}
	return args
}

// ParseStatusOutput reads the lines StatusScript printed. It returns one
// RepoStatus for each of dirs, in order, with Path set to that dir. A repository
// with no status line, or with a failed line, keeps zero values and an empty
// Head. A line that names no dir of dirs is ignored. A line that is neither a
// status nor a failed line, whose head is not an object name or "-", whose
// branch is not a name, or whose counts are not non-negative integers, is an
// error, and so is a repository named twice. The dir of a status line is what
// follows its fifth space, so a dir may hold spaces. A cut output is an error
// too (errOutputCut).
func ParseStatusOutput(out []byte, dirs []string) ([]agentworkspace.RepoStatus, error) {
	if outputCut(out) {
		return nil, errOutputCut
	}
	rows := make([]agentworkspace.RepoStatus, len(dirs))
	for i, d := range dirs {
		rows[i].Path = d
	}
	seen := make([]bool, len(dirs))
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		kind, rest, _ := strings.Cut(line, " ")
		switch kind {
		case "failed":
			if rest == "" {
				return nil, fmt.Errorf("checkout: status output line %q names no directory", line)
			}
			if k := slices.Index(dirs, rest); k >= 0 {
				if seen[k] {
					return nil, fmt.Errorf("checkout: status output names %s twice", rest)
				}
				seen[k] = true
			}
		case "status":
			f := strings.SplitN(rest, " ", 5)
			if len(f) != 5 || f[4] == "" {
				return nil, fmt.Errorf("checkout: status output line %q is not a status line", line)
			}
			head, branch, dir := f[0], f[1], f[4]
			if head != "-" && !isOID(head) {
				return nil, fmt.Errorf("checkout: status output line %q has no object name for its head", line)
			}
			if branch != "-" && !validBranch(branch) {
				return nil, fmt.Errorf("checkout: status output line %q has no branch name", line)
			}
			dirty, err := statusCount(f[2])
			if err != nil {
				return nil, fmt.Errorf("checkout: status output line %q: %w", line, err)
			}
			ahead, err := statusCount(f[3])
			if err != nil {
				return nil, fmt.Errorf("checkout: status output line %q: %w", line, err)
			}
			k := slices.Index(dirs, dir)
			if k < 0 {
				continue
			}
			if seen[k] {
				return nil, fmt.Errorf("checkout: status output names %s twice", dir)
			}
			seen[k] = true
			if head != "-" {
				rows[k].Head = head
			}
			if branch != "-" {
				rows[k].Branch = branch
			}
			rows[k].Dirty, rows[k].Ahead = dirty, ahead
		default:
			return nil, fmt.Errorf("checkout: status output line %q is not a status or failed line", line)
		}
	}
	return rows, nil
}

// statusCount parses a count StatusScript printed: digits only, and a number
// an int holds.
func statusCount(s string) (int, error) {
	if !isDigits(s) {
		return 0, fmt.Errorf("count %q is not a non-negative integer", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("count %q: %w", s, err)
	}
	return n, nil
}

// validBranch is whether s is a branch name StatusScript may print: non-empty,
// without a space, a control character or DEL, and not starting with "-".
func validBranch(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for i := range len(s) {
		if s[i] <= ' ' || s[i] == 0x7f {
			return false
		}
	}
	return true
}
