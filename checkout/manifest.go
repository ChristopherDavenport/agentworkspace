package checkout

// The manifest records what a place was made from, in the place's state
// directory. It is written first, with fsync, and updated before each pin,
// clone and volume, so a place that was not finished can be unmade and one
// that was can be recovered. The design is docs/checkout.md, Recovery.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// manifestVersion is the version of the manifest format this package writes,
// and the only one it reads.
const manifestVersion = 1

// Manifest is the record of one place: its identity, the container it runs
// in, what the container was given, and what each repository was cloned from.
type Manifest struct {
	// ID names the place. It is also the name of the pins in the person's
	// repositories.
	ID string `json:"id"`
	// Location is the absolute host path the place was made over.
	Location string `json:"location"`
	// Mode is the mode the place was made in: "rw" for rw mode, and "" for clone
	// mode.
	Mode string `json:"mode,omitempty"`
	// RW is the rw plan the place was made from, which records what it covers,
	// what it makes read-only and the identities a return checks. It is nil for
	// a clone-mode place.
	RW *RWPlan `json:"rw,omitempty"`
	// Made is whether Make finished. An unfinished place is unmade, never
	// packed.
	Made bool `json:"made"`
	// ContainerName is the container's name, recorded before the container is
	// created, so a crash in between still finds it.
	ContainerName string `json:"container_name,omitempty"`
	// ContainerID is the container's id, recorded once it exists.
	ContainerID string `json:"container_id,omitempty"`
	// ImageID is the content id of the image the place runs.
	ImageID string `json:"image_id,omitempty"`
	// ImagePath is the PATH the image sets for its processes, read at Make. The
	// after-fetch steps, a plan's baseline and ExecArgv's commands run with it,
	// so a tool the image installs off the fixed PATH (a rust image's cargo, say)
	// is found. It is fixedPATH when the image sets none.
	ImagePath string `json:"image_path,omitempty"`
	// Runtime is the isolation runtime the place runs with.
	Runtime agentworkspace.Runtime `json:"runtime,omitempty"`
	// User is the user the place's processes run as.
	User string `json:"user,omitempty"`
	// Workdir is the directory the place starts in, relative to the Location, as
	// Made.Workdir gives it: the container's working directory is the Location
	// joined with it. "" is the Location itself, which a place made before this was
	// recorded also takes.
	Workdir string `json:"workdir,omitempty"`
	// Limits are the resource limits the place was made with.
	Limits agentworkspace.MakeLimits `json:"limits"`
	// Mounts are every mount the place has, object directories included, in
	// the order they were made.
	Mounts []Mount `json:"mounts,omitempty"`
	// Repos are the repositories of the place, one entry for each clone.
	Repos []ManifestRepo `json:"repos,omitempty"`
	// Ignored are the directories the repositories ignore as a whole, relative
	// to the location, as the walk found them. Their overlays are remounted
	// when their volumes survive.
	Ignored []string `json:"ignored,omitempty"`
	// StartBareLike are the directories of the location, relative to it, that
	// looked like a bare repository at Make (rwBareLike) and were not recorded
	// git directories. A return does not rename their HEAD: the person's tree had
	// them before the place. Empty for a clone-mode place.
	StartBareLike []string `json:"start_bare_like,omitempty"`
	// StartBareState is each StartBareLike directory's state at Make (bareState):
	// the kinds of its HEAD, objects and refs, and its HEAD's content. A return
	// notes a directory whose state changed. Empty when none was kept.
	StartBareState map[string]string `json:"start_bare_state,omitempty"`
	// Unclonable are the absolute host paths of the repositories the place does
	// not clone: those bound read-only, and those left out of the place. A fetch
	// refuses a directory in one of them.
	Unclonable []string `json:"unclonable,omitempty"`
	// Ecosystems are the names of the ecosystems the place was made with, from
	// the maker's config. A fetch names one of them.
	Ecosystems []string `json:"ecosystems,omitempty"`
	// FetchHosts maps each ecosystem to the hosts its fetch may reach, as Make
	// read them from the maker's config. A fetch reaches only these: the hosts a
	// request names are cut to the ones recorded for its ecosystem, so a config
	// change after Make cannot widen the place.
	FetchHosts map[string][]string `json:"fetch_hosts,omitempty"`
	// Network is the network the place was made on, as the request named it: its
	// mode, and the hosts an allow network reaches. A place made before this was
	// recorded has none, which is network none.
	Network *agentworkspace.PlaceNetwork `json:"network,omitempty"`
	// Services are the place's services as Make recorded them: the request's, each image's
	// content id and declared volumes. A place made without services has none.
	Services *ManifestServices `json:"services,omitempty"`
	// Group is the group the place was made in. A place that rests leaves it, and is in
	// none when it is reopened, which clears this.
	Group *container.Group `json:"group,omitempty"`
	// Caches are the ecosystem caches of the place's ecosystems, as Make resolved
	// them, in the order the request names the ecosystems. They are recorded
	// before the container is made and are never in Mounts: a cache is mounted
	// by the place's own container, and a rerun's one-shot never takes one (rerun.go).
	Caches []ManifestCache `json:"caches,omitempty"`
	// SleepPID is the place's keep-alive process: the real sleep, recorded at
	// Make before anything else runs in the place. Zero when none was recorded.
	SleepPID int `json:"sleep_pid,omitempty"`
	// OutsideUpper is the host path of the upper directory of the overlay of
	// the Location, which the place gets when the Location is not itself one
	// repository. It is "" when the Location is one repository.
	OutsideUpper string `json:"outside_upper,omitempty"`
	// Volumes are the overlay volumes the place made, by name.
	Volumes []string `json:"volumes,omitempty"`
	// Tmpfs are the writable memory mounts the place was given, so a recovery
	// run can rebuild them.
	Tmpfs []Tmpfs `json:"tmpfs,omitempty"`
	// Abandoned is whether Abandon ended the place without landing its work.
	// An abandoned place keeps its state directory only when a repository's
	// bundle or clone is kept in it.
	Abandoned bool `json:"abandoned,omitempty"`
	// Disabled are the notes of the git entries an rw return or abandon disabled
	// because the session made them (each names the rename that restores it), and
	// of what its disable scan could not search or disable. A return tried again
	// says them again. Empty for a clone-mode place.
	Disabled []string `json:"disabled,omitempty"`
	// Abandoning is whether an Abandon has begun on the place. It is set before the
	// abandon packs anything, so a crash in the middle leaves a place a sweep
	// finishes by abandoning it, never by returning it: the work it packed is not
	// landed. An abandon that finishes sets Abandoned and Ended.
	Abandoning bool `json:"abandoning,omitempty"`
	// Returning is whether a return has begun on the place. It is set before
	// the first kill of a return, and stays set when the return must be tried
	// again: a place being returned takes no Fetch.
	Returning bool `json:"returning,omitempty"`
	// Rerun is whether a return could not stop the place's processes, so its pack
	// runs in fresh containers over the place's volumes (rerun.go). It is set
	// before the place's container is removed, so a crash after that resumes with
	// the rerun.
	Rerun bool `json:"rerun,omitempty"`
	// LostWorktrees are the worktrees of the place's clones that a return could
	// not keep: those a fresh container lacks, under a memory mount or a gone
	// volume, and those the place's own pack found missing. Each is named once,
	// and every return reports them, so a return tried again still does.
	LostWorktrees []string `json:"lost_worktrees,omitempty"`
	// Ended is whether the place is over: its container and overlays are
	// ended, and nothing is left for a return to do. A return or an abandon
	// sets it when it keeps the state directory for the work kept in it, so a
	// later Sweep leaves that work alone. An abandoned place is ended too.
	Ended bool `json:"ended,omitempty"`
	// Persistent is whether the place outlives its session. Sweep leaves a
	// persistent place whose container runs alone, and DockerMaker.Persistent finds
	// it by its location.
	Persistent bool `json:"persistent,omitempty"`
	// DerivedFrom is the id of the place this one was derived from (Derive), or
	// "" for a place Make made. It records where the place came from and decides
	// nothing about its life. A derived place is clone mode and never persistent.
	DerivedFrom string `json:"derived_from,omitempty"`
	// Run is whether the directory is a Run's: its clones, overlays and quarantine
	// for as long as the run lasts, which Sweep removes once nobody holds its lock.
	Run bool `json:"run,omitempty"`
	// Runs counts the runs made from the place, which number the directories under
	// runs/ that keep their output.
	Runs int `json:"runs,omitempty"`
	// BaselineKey is the key of the baseline cache the place's per-place caches
	// lie over (baseline.go), or "" for a place with none.
	BaselineKey string `json:"baseline_key,omitempty"`
	// RestingSince is when a derived place began to rest: its session ended
	// unreturned, and the place is kept, with its container stopped, until it is
	// reopened or the maker's resting bound passes. Zero for a place that is not
	// resting.
	RestingSince time.Time `json:"resting_since,omitzero"`
	// HeldSince is when a derived place's return began to hold work: past the
	// maker's resting bound a Sweep lands it. Zero for a place that holds none, and
	// for one returned before this was recorded, which a Sweep then stamps.
	HeldSince time.Time `json:"held_since,omitzero"`
	// Stopped is whether Rest, or a sweep that found the place unheld, stopped its
	// container.
	Stopped bool `json:"stopped,omitempty"`
	// Brought is whether the work a derived place held was brought into a running
	// place, which ends it: BroughtInto and BroughtAs are that place and the name the
	// branches were written under, BroughtAt when.
	Brought     bool      `json:"brought,omitempty"`
	BroughtInto string    `json:"brought_into,omitempty"`
	BroughtAs   string    `json:"brought_as,omitempty"`
	BroughtAt   time.Time `json:"brought_at,omitzero"`
	// BroughtRefs is what an earlier version recorded of a bring. It is read, to
	// tell its manifests (ReadManifest), and no bring writes it.
	BroughtRefs []agentworkspace.BroughtRepo `json:"brought_refs,omitempty"`
	// Recorded is the Made Make returned for the place, written when Make finished.
	// DockerMaker.Persistent returns it as it is, so a found place has the place
	// statement, descriptor, repositories and notes it was made with. It is nil for
	// a place Make did not finish, and for a persistent place made before this was
	// recorded.
	Recorded *agentworkspace.Made `json:"recorded,omitempty"`
	// Version is the format version, which is 1.
	Version int `json:"version"`
}

// Mount is one mount the place was given.
type Mount struct {
	// Source is the host path or volume name the mount is made from.
	Source string `json:"source"`
	// Target is the path the mount has in the container.
	Target string `json:"target"`
	// ReadOnly is whether the mount is read-only.
	ReadOnly bool `json:"read_only,omitempty"`
	// Kind is the kind of mount, as the container backend names it.
	Kind string `json:"kind,omitempty"`
}

// ManifestCache is one ecosystem cache a place records: where its host directory
// is, where the place sees it, and why it is not mounted when it is not. Skipped
// is empty for a cache that is to be mounted.
type ManifestCache struct {
	// Ecosystem is the name of the ecosystem the cache belongs to.
	Ecosystem string `json:"ecosystem"`
	// Name keys the cache within its ecosystem.
	Name string `json:"name"`
	// Access is "shared" (read-only, or an overlay where Overlay is set) or
	// "per-place" (the place's own, writable).
	Access string `json:"access"`
	// Overlay is whether the place writes into the shared cache through an overlay
	// of the host's copy.
	Overlay bool `json:"overlay,omitempty"`
	// HostDir is the host directory the cache resolved to, absolute and with its
	// symlinks resolved. Empty when the resolver gave none.
	HostDir string `json:"host_dir,omitempty"`
	// HostMissing is whether HostDir does not exist yet. It is not skipped for that:
	// the place mounts an empty lower there.
	HostMissing bool `json:"host_missing,omitempty"`
	// PlacePath is the container path the place sees the cache at, as
	// ecosystem.Member states it.
	PlacePath string `json:"place_path,omitempty"`
	// Env is the variable the place sets to the cache's path, if any.
	Env string `json:"env,omitempty"`
	// Skipped is why the cache is not mounted: the resolver's error, the refusal
	// that kept it out of the place, or a mount that could not be made. Empty when
	// it is mounted.
	Skipped string `json:"skipped,omitempty"`
	// Under is the cache's Under: the directory below the home Env names, which the
	// cache is mounted at. Empty for a cache at its own path.
	Under string `json:"under,omitempty"`
	// Volume is the overlay volume the cache is mounted from. It is filled in when
	// the caches are mounted.
	Volume string `json:"volume,omitempty"`
	// Dir is the host directory the cache's mount is made from, when it is the
	// place's own: a per-place cache's directory, or the empty lower directory of an
	// overlay whose host directory is missing. It is filled in when the caches are
	// mounted.
	Dir string `json:"dir,omitempty"`
	// Fallback is why an overlay cache is a read-only bind of its host directory
	// instead: overlays are not available on this host. Empty when it is an overlay.
	Fallback string `json:"fallback,omitempty"`
	// Removed is whether the cache's volume and directories are gone. A place's
	// caches are removed at every end (removeCaches), and a removal that finds
	// them removed does nothing.
	Removed bool `json:"removed,omitempty"`
}

// Tmpfs is a writable memory mount the place was given: docker's --tmpfs at
// Target, capped at Size bytes (0 for docker's default), with Mode's permission
// bits and sticky bit.
type Tmpfs struct {
	// Target is the path the mount has in the container.
	Target string `json:"target"`
	// Size caps the mount in bytes; 0 leaves docker's default.
	Size int64 `json:"size,omitempty"`
	// Mode is the mount's permission bits, with os.ModeSticky for the sticky bit.
	Mode os.FileMode `json:"mode"`
}

// ManifestRepo is one repository of a place, as the manifest records it: where
// it is, its clone, and the state the clone started from.
type ManifestRepo struct {
	// Path is the repository's top level on the host.
	Path string `json:"path"`
	// Clone is the clone's directory on the host. An rw place has no clone: its
	// repositories' git directories are the place's own (gitdirs/<n>), and Clone
	// is "" for each. Such a repository is named in the state directory by its
	// index (repoName).
	Clone string `json:"clone,omitempty"`
	// GitDir is the state-directory path (gitdirs/<n>) of the repository's own
	// git directory in an rw place, "" when it has none. GitFile is the path
	// (gitfiles/<i>) of the generated .git file at the repository, and GitOwner
	// the path of the git directory that file names (the owner's). An rw return
	// keeps only the git entries of the repositories it keeps, and their owners'.
	GitDir   string `json:"git_dir,omitempty"`
	GitFile  string `json:"git_file,omitempty"`
	GitOwner string `json:"git_owner,omitempty"`
	// GitHead is the state-directory path of the HEAD file of the repository's own
	// git directory: gitdirs/<n>/HEAD for a repository with a git directory,
	// gitdirs/<n>/worktrees/<w>/HEAD for a linked worktree and
	// gitdirs/<n>/modules/<name>/HEAD for a submodule, each under its owner's
	// git directory. A return reads what the place's HEAD names from it as data.
	// "" when the place built no git directory for the repository.
	GitHead string `json:"git_head,omitempty"`
	// Objects are the person's object directories for the repository. The host's
	// own repositories of it (the pin, a quarantine, what a return holds) borrow
	// them. An rw place mounts each; a clone has its own objects.
	Objects []string `json:"objects,omitempty"`
	// StartBranch is the full ref HEAD named at the start, such as
	// refs/heads/main. It is "" when the start was detached.
	StartBranch string `json:"start_branch,omitempty"`
	// StartHead is the commit HEAD named at the start.
	StartHead string `json:"start_head,omitempty"`
	// StartRefs is every ref in the clone when it was made, by name, with the
	// object each names.
	StartRefs map[string]string `json:"start_refs,omitempty"`
	// RefsLeftOut are the repository's branches, remote branches and tags that are
	// not in the clone, since the history it starts from does not hold their
	// commits.
	RefsLeftOut []string `json:"refs_left_out,omitempty"`
	// StartStashes are the commits of the stash list when an rw place was made,
	// newest first: the person's own stashes. A return does not carry them back,
	// since they are in the person's repository already. Empty for clone mode.
	StartStashes []string `json:"start_stashes,omitempty"`
	// StartTree is the clone's working tree as a tree, before the place runs.
	StartTree string `json:"start_tree,omitempty"`
	// Stash is the commit git stash create made of the person's tracked
	// changes, or "" on a clean tree.
	Stash string `json:"stash,omitempty"`
	// Pins are the refs the clone pinned in the person's repository, so gc
	// keeps the objects the host's repositories of the clone borrow.
	Pins []string `json:"pins,omitempty"`
	// From is the branch the clone started from, when a resume branch was
	// used, and "" otherwise.
	From string `json:"from,omitempty"`
	// ReadOnly is whether the repository is bound read-only, not cloned.
	ReadOnly bool `json:"read_only,omitempty"`
	// Excludes is the exact text of the clone's .git/info/exclude as the maker left it
	// when it made the clone: the repository's and the person's excludes, and the mount
	// points and copied files of the place. It is the ignore rules the tree's name is
	// made with (NamedSnapshotScript), recorded host side because the place can edit its
	// own file. Nil for a place made before they were recorded, whose tree has no name.
	Excludes *string `json:"excludes,omitempty"`
	// Pin is whether the place's state directory holds a pin repository for the
	// clone (pin/<clone>.git), which keeps the clone's start tree where the place
	// cannot write it. A place made before pins were kept has none, and so is not
	// one to derive from.
	Pin bool `json:"pin,omitempty"`
	// Snapshot is the commit a derived place's clone began at: the snapshot of
	// the source place's work, or, when that had none, a commit of the start
	// tree on the start head. It is "" for a clone Make made.
	Snapshot string `json:"snapshot,omitempty"`
	// Returned are the heads a derived place's return holds for this repository,
	// as the host listed them in returned/<clone>.git: each ref's name there and
	// its oid. It is empty for a place that is not derived, and for a derived one
	// with no work.
	Returned []HeldHead `json:"returned,omitempty"`
	// PinFrom is whether the pin's start tree is the tip of a branch an earlier
	// place wrote (the clone was made with From), not the person's own working
	// tree. Such a pin is not to restore files from.
	PinFrom bool `json:"pin_from,omitempty"`
	// Gitlinks are the nested clones inside this one, by path, each at the
	// commit it started at: the gitlinks TreeOfWith took for StartTree. It is
	// empty when no nested clone is mounted in this one.
	Gitlinks map[string]string `json:"gitlinks,omitempty"`
	// Committed is what the commit step of a return did to the clone's
	// worktrees: "committed", "clean", "left" (rw: the worktree differs from HEAD
	// and is kept in the person's tree, uncommitted) or "failed: <reason>". It is
	// "" before that step has run for the clone.
	Committed string `json:"committed,omitempty"`
	// CleanTree is the tree the commit step computed for the clone's main worktree,
	// under the rules the maker recorded (the name a plan run over the place
	// records), when it found the worktree clean. "" otherwise, and for a place
	// whose commit step ran before it was recorded or ran without recorded rules.
	CleanTree string `json:"clean_tree,omitempty"`
	// Bundle is the host path of the bundle a return saved of the clone's moved
	// refs, or "" when none is saved.
	Bundle string `json:"bundle,omitempty"`
	// DroppedRefs are the refs of the clone a return dropped, by name, because
	// their names are not ones a return carries. The clone keeps them, so the
	// repository is not clean while any remains.
	DroppedRefs []string `json:"dropped_refs,omitempty"`
	// LeftOut says, of each brought branch a return did not carry on its own, which
	// head it travels with.
	LeftOut []string `json:"left_out,omitempty"`
	// Stashes is how many stashes the place's git directory held when the pack
	// counted them (StashScript), for an rw repository: each is bundled under a
	// temporary ref. nil when no pack or abandon has counted them.
	Stashes *int `json:"stashes,omitempty"`
	// StashUnknown is set in memory only, by an abandon whose count of the
	// stashes failed (rwCountStashes): the repository is then kept as if it had
	// stashes. It is never written, so each abandon counts again.
	StashUnknown bool `json:"-"`
	// Landed is whether the clone's work is in the person's repository, or
	// whether there was none to land.
	Landed bool `json:"landed,omitempty"`
	// Err is the last error a return met for this repository, or "" when none.
	Err string `json:"err,omitempty"`
	// Retryable is whether Err is worth another return.
	Retryable bool `json:"retryable,omitempty"`
	// LandedBranch, LandedHead and LandedCommits are what the landing of the
	// clone's work reported: the branch it landed on, the commit it landed at,
	// and the commits it brought. A return that finds the repository landed
	// reports them again.
	LandedBranch  string `json:"landed_branch,omitempty"`
	LandedHead    string `json:"landed_head,omitempty"`
	LandedCommits int    `json:"landed_commits,omitempty"`
	// LandedRefs are the heads of the clone's bundle that landed, each with the
	// branch it landed on. A return moves the person's HEAD only to one of these,
	// never to the first of them.
	LandedRefs []LandedRef `json:"landed_refs,omitempty"`
	// LandedReview is the review items the landing raised, which a later return
	// reports again with the rest.
	LandedReview []agentworkspace.ReviewItem `json:"landed_review,omitempty"`
	// LandErr is why a landing of a derived place's held work was refused for good,
	// after which it is not tried again. It is never cleared: the held work does not
	// change after the return, so another try would meet the same refusal. Heads that
	// landed before the refusal stay in the person's repository; they passed the
	// landing's checks and are the person's now.
	LandErr string `json:"land_err,omitempty"`
}

// HeldHead is one head of a derived place's returned work: the ref it is held
// under in the place's returned repository, and the commit it names.
type HeldHead struct {
	Ref string `json:"ref"`
	OID string `json:"oid"`
}

// WriteManifest writes m to dir/manifest.json. It writes the format version
// this package reads, and it does so atomically: the manifest is written to a
// temporary file in dir, fsynced, renamed over manifest.json, and then dir
// itself is fsynced, so a crash leaves either the old manifest or the new one.
func WriteManifest(dir string, m Manifest) error {
	m.Version = manifestVersion
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("checkout: encode the manifest: %w", err)
	}
	return writeAtomic(dir, filepath.Join(dir, "manifest.json"), append(data, '\n'))
}

// writeAtomic writes data to name, which lies in dir, by a temporary file that
// is fsynced and renamed into place, and then fsyncs dir.
func writeAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, "manifest-*.tmp")
	if err != nil {
		return fmt.Errorf("checkout: write %s: %w", name, err)
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpName, name)
	}
	if err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("checkout: write %s: %w", name, err)
	}
	return syncDir(dir)
}

// syncDir fsyncs the directory dir, so a rename in it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("checkout: sync %s: %w", dir, err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("checkout: sync %s: %w", dir, err)
	}
	return nil
}

// manifestFile is the path of dir's manifest.
func manifestFile(dir string) string {
	return filepath.Join(dir, "manifest.json")
}

// ReadManifest reads dir/manifest.json. It refuses a manifest whose version is
// not the one this package reads, so an older or newer format is never taken
// for this one. A leftover temporary file in dir is ignored.
func ReadManifest(dir string) (Manifest, error) {
	file := manifestFile(dir)
	data, err := os.ReadFile(file)
	if err != nil {
		return Manifest{}, fmt.Errorf("checkout: read the manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("checkout: manifest in %s: %w", dir, err)
	}
	if m.Version != manifestVersion {
		return Manifest{}, fmt.Errorf("checkout: manifest in %s has version %d; this package reads version %d", dir, m.Version, manifestVersion)
	}
	// An earlier version brought work into refs/remotes/derived/, which a return does
	// not carry, and kept the held repositories: while they are there the work is
	// held, not brought.
	if m.Brought && len(m.BroughtRefs) > 0 {
		if _, err := os.Stat(filepath.Join(dir, returnedDir)); err == nil {
			m.HeldSince = cmp.Or(m.HeldSince, m.BroughtAt)
			m.Brought, m.BroughtInto, m.BroughtAs, m.BroughtAt = false, "", "", time.Time{}
		}
	}
	return m, nil
}

// UpdateManifest reads dir's manifest, applies update to it and writes it
// back. It does not take the state directory's lock; a caller that needs one
// holds it through LockDir. For a place it marks as ended, whose directory then
// stays for the work kept in it, it also records where the pins of that work are,
// beside the directory, for a Sweep after the directory is removed.
func UpdateManifest(dir string, update func(*Manifest)) error {
	m, err := ReadManifest(dir)
	if err != nil {
		return err
	}
	update(&m)
	if m.Ended {
		if err := notePins(dir, m); err != nil {
			return err
		}
	}
	return WriteManifest(dir, m)
}
