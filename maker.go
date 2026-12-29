package agentworkspace

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// runtimeNamePattern is the form of a docker runtime name: letters, digits, dots,
// underscores and hyphens.
var runtimeNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// RuntimeFamily is the runtime a docker runtime name belongs to, by its prefix:
// runc for "runc" and "io.containerd.runc.*", runsc for "runsc*" and
// "io.containerd.runsc*", kata for "kata*" and "io.containerd.kata*". It is ""
// for a name of none of the three, and for a name with a character outside
// [A-Za-z0-9._-]. A place's runtime is named as docker names it, and the family
// is what the place statement and the isolation rules say.
func RuntimeFamily(name string) Runtime {
	if !runtimeNamePattern.MatchString(name) {
		return ""
	}
	switch {
	case name == "runc" || strings.HasPrefix(name, "io.containerd.runc."):
		return RuntimeRunc
	case strings.HasPrefix(name, "runsc") || strings.HasPrefix(name, "io.containerd.runsc"):
		return RuntimeRunsc
	case strings.HasPrefix(name, "kata") || strings.HasPrefix(name, "io.containerd.kata"):
		return RuntimeKata
	}
	return ""
}

// MakeMode is how a location on the computer is given to the agent: as
// clones of its repositories, or, reserved for later, as the repositories
// themselves. The design is docs/checkout.md.
type MakeMode string

const (
	// ModeClone is the default. The place holds clones of the person's
	// repositories, and the work comes back as git objects only.
	ModeClone MakeMode = "clone"
	// ModeRW gives the agent the person's own repositories to write, in
	// place. The place is not isolated: the person's tree is live. What the
	// person's git configuration names, and husky's hook files, are read-only
	// in it, but what a hook runs from the tree, node_modules/.bin included,
	// is not, so the person's next git command is not made safe: clone mode is
	// for that. A Maker that does not support it refuses it with
	// ErrModeUnsupported.
	ModeRW MakeMode = "rw"
)

// ErrModeUnsupported is the error a Maker returns, wrapped with the mode's
// name, for a mode it does not support. Test it with errors.Is.
var ErrModeUnsupported = errors.New("agentworkspace: mode not supported")

// Valid reports whether m is a mode a request may name: the empty mode,
// which means ModeClone, or ModeClone or ModeRW. Valid does not decide
// whether a Maker supports the mode; MakeRequest.Check does that.
func (m MakeMode) Valid() bool {
	return m == "" || m == ModeClone || m == ModeRW
}

// MakeRequest asks a Maker to make a place over a location on the
// computer. It is what a caller sends, so it serialises to JSON. A caller
// cannot widen the place through the user, the environment or the read-only
// offering binary: those are options of the Maker's constructor, not fields
// here. The network is a field, and a caller may ask for any hosts once the
// Maker lists `allow` among its networks, so a Maker served to untrusted
// callers should not list it.
type MakeRequest struct {
	// Location is the absolute, clean host path the place is made over:
	// one repository, or a folder holding several.
	Location string `json:"location"`
	// Workdir is the directory the person started in, relative to the
	// location. "" or "." is the location itself. It is the working
	// directory the agent starts in, in the place.
	Workdir string `json:"workdir,omitempty"`
	// Mode is how the location is given to the agent. The empty mode
	// means ModeClone.
	Mode MakeMode `json:"mode,omitempty"`
	// Image is the container image the place runs.
	Image string `json:"image,omitempty"`
	// Runtime is the place's isolation runtime, as the place statement
	// names it.
	Runtime Runtime `json:"runtime,omitempty"`
	// Limits are the resource limits the place asks for. Its zero fields
	// are not set. The place statement's Limits, which carries a Source,
	// is a different type.
	Limits MakeLimits `json:"limits"`
	// Ecosystems names the ecosystems to set up, from the maker's config.
	// Each name is non-empty and appears once.
	Ecosystems []string `json:"ecosystems,omitempty"`
	// Labels are labels the place's container carries.
	Labels map[string]string `json:"labels,omitempty"`
	// From names earlier work to resume, each on a branch in one of the
	// person's repositories.
	From []ResumeFrom `json:"from,omitempty"`
	// Network is the network the place runs on. Nil takes the maker's
	// default, which is none. A maker refuses a mode it does not allow.
	Network *PlaceNetwork `json:"network,omitempty"`
	// Persistent makes the place one that lives across sessions: Sweep leaves it
	// running while its container runs, and DockerMaker.Persistent finds it again
	// by its location. Until it is returned or abandoned, a place over the same
	// location is refused, persistent or not.
	Persistent bool `json:"persistent,omitempty"`
	// Services are the containers that run beside the place for as long as it does,
	// by name on the environment's network. A Maker that cannot run them refuses a
	// request that names any. They are checked by ValidateServices and its caps.
	Services []Service `json:"services,omitempty"`
	// Group, when set, puts the place on a network it shares with the group's other
	// members. A Maker that does not allow groups refuses it, and so does one asked for it
	// in rw mode or for a persistent place.
	Group *PlaceGroup `json:"group,omitempty"`
}

// MakeLimits are the resource limits a request asks a place for. A zero
// field is not set. It is not the place statement's Limits, which says
// who knows the limits and so carries a Source.
type MakeLimits struct {
	// CPUs is the number of CPUs the place may use.
	CPUs float64 `json:"cpus,omitempty"`
	// MemoryBytes is the memory the place may use, in bytes.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	// PIDs is the number of processes the place may run.
	PIDs int `json:"pids,omitempty"`
}

// ResumeFrom names earlier work to resume: a branch in one of the person's
// repositories, which the new place's work fast-forwards.
type ResumeFrom struct {
	// Path is the repository's path relative to the location. "." is the
	// location itself.
	Path string `json:"path"`
	// Branch is the branch in that repository. It must exist there before
	// anything is made.
	Branch string `json:"branch"`
}

// Check reports every way r breaks the request rules, joined. It returns
// nil for a valid request. The location must be an absolute, clean path.
// The mode must be a known one, clone or rw; whether a Maker supports the
// mode is the Maker's to say, with ErrModeUnsupported. The runtime must
// be empty or a docker runtime name whose RuntimeFamily is runc, runsc or
// kata. The limits must not be negative, and CPUs
// must be a finite number. The workdir must be a local, clean path, and so
// must a resume path, which may also be "."; a resume branch must be named.
// An ecosystem name must be non-empty and listed once. A network, when given,
// must be a PlaceNetwork that checks (see PlaceNetwork), and a group a PlaceGroup that
// checks, in clone mode and not persistent.
func (r MakeRequest) Check() error {
	var errs []error
	if r.Location == "" || !filepath.IsAbs(r.Location) || filepath.Clean(r.Location) != r.Location {
		errs = append(errs, fmt.Errorf("agentworkspace: location %q is not an absolute, clean path", r.Location))
	}
	if !r.Mode.Valid() {
		errs = append(errs, fmt.Errorf("agentworkspace: mode %q is not clone or rw", string(r.Mode)))
	}
	if r.Runtime != "" && RuntimeFamily(string(r.Runtime)) == "" {
		errs = append(errs, fmt.Errorf("agentworkspace: runtime %q is not a runc, runsc or kata runtime name", string(r.Runtime)))
	}
	switch {
	case math.IsNaN(r.Limits.CPUs) || math.IsInf(r.Limits.CPUs, 0):
		errs = append(errs, fmt.Errorf("agentworkspace: limit cpus %v is not a finite number", r.Limits.CPUs))
	case r.Limits.CPUs < 0:
		errs = append(errs, fmt.Errorf("agentworkspace: limit cpus %v is negative", r.Limits.CPUs))
	}
	if r.Limits.MemoryBytes < 0 {
		errs = append(errs, fmt.Errorf("agentworkspace: limit memory_bytes %d is negative", r.Limits.MemoryBytes))
	}
	if r.Limits.PIDs < 0 {
		errs = append(errs, fmt.Errorf("agentworkspace: limit pids %d is negative", r.Limits.PIDs))
	}
	if r.Workdir != "" && (!filepath.IsLocal(r.Workdir) || filepath.Clean(r.Workdir) != r.Workdir) {
		errs = append(errs, fmt.Errorf("agentworkspace: workdir %q is not a local, clean path in the location", r.Workdir))
	}
	for i, f := range r.From {
		switch {
		case f.Path != "." && !filepath.IsLocal(f.Path):
			errs = append(errs, fmt.Errorf("agentworkspace: resume %d path %q is not local to the location", i, f.Path))
		case f.Path != "." && filepath.Clean(f.Path) != f.Path:
			errs = append(errs, fmt.Errorf("agentworkspace: resume %d path %q is not clean", i, f.Path))
		}
		if f.Branch == "" {
			errs = append(errs, fmt.Errorf("agentworkspace: resume %d at %q names no branch", i, f.Path))
		}
	}
	listed := map[string]bool{}
	for _, e := range r.Ecosystems {
		switch {
		case e == "":
			errs = append(errs, errors.New("agentworkspace: an ecosystem name is empty"))
		case listed[e]:
			errs = append(errs, fmt.Errorf("agentworkspace: ecosystem %q is listed twice", e))
		}
		listed[e] = true
	}
	if r.Network != nil {
		errs = append(errs, r.Network.check())
	}
	if r.Group != nil {
		errs = append(errs, r.Group.Check())
		if r.Mode == ModeRW || r.Persistent {
			errs = append(errs, errors.New("agentworkspace: a group is for a clone-mode place of one session: an rw place writes the person's own tree, and a persistent one outlives the group"))
		}
	}
	return errors.Join(errs...)
}

// Made is what Make returns: the place it made, and what the maker found
// while making it.
type Made struct {
	// ID names the place in later calls: Fetch, Return, Discards, Status,
	// Abandon.
	ID string `json:"id"`
	// Workdir echoes the request's Workdir: the directory the place starts
	// in, relative to the location.
	Workdir string `json:"workdir,omitempty"`
	// Descriptor is what the session records about the place.
	Descriptor Descriptor `json:"descriptor"`
	// Place is the place statement of the place.
	Place Place `json:"place"`
	// Repos are the repositories the place holds.
	Repos []Repo `json:"repos,omitempty"`
	// DeepDirs counts the directories past the walk depth. They are
	// counted, not walked, so the repositories in them are not seen.
	DeepDirs int `json:"deep_dirs,omitempty"`
	// FetchHosts maps each ecosystem to the hosts its fetch may reach. The
	// maker's config is the only source of it.
	FetchHosts map[string][]string `json:"fetch_hosts,omitempty"`
	// Notes say what was left out of the place: overlays, files not
	// copied, and a resume branch that is gone.
	Notes []string `json:"notes,omitempty"`
	// Persistent is whether the place is a persistent one (MakeRequest.Persistent).
	Persistent bool `json:"persistent,omitempty"`
}

// Repo is one repository a place holds.
type Repo struct {
	// Path is the repository's path relative to the location. "." is the
	// location itself, so Path is always present.
	Path string `json:"path"`
	// Head is the start oid.
	Head string `json:"head,omitempty"`
	// Branch is the start branch, and "" when the start is detached.
	Branch string `json:"branch,omitempty"`
	// Remote is the repository's remote, as the person's repository names
	// it.
	Remote string `json:"remote,omitempty"`
	// Unclonable is the reason the repository is not cloned. It is set for an
	// unclonable repository, which reaches a Made only when it is ignored, and
	// for a nested repository that a resume branch's file or link stands in the
	// way of, which the place leaves out.
	Unclonable string `json:"unclonable,omitempty"`
	// ReadOnly is whether an ignored, unclonable repository is bound
	// read-only.
	ReadOnly bool `json:"read_only,omitempty"`
}

// FetchRequest is what the model may ask for through its fetch tool: an
// ecosystem, a directory and the packages to add, and nothing else. It
// never carries commands, hosts, environment or host paths. The maker
// builds the fetch job from its own ecosystem config, so a request cannot
// change what runs or where it reaches. Dir is relative to the location.
type FetchRequest struct {
	// Ecosystem names the ecosystem, from the maker's config.
	Ecosystem string `json:"ecosystem"`
	// Dir is the directory the dependencies are added in, relative to the
	// location. "" and "." are the location itself.
	Dir string `json:"dir,omitempty"`
	// Add lists the packages to add, as the ecosystem names them.
	Add []string `json:"add,omitempty"`
}

// Check reports every way r breaks the fetch request rules, joined. It
// returns nil for a valid request. The ecosystem must be named. Dir must be
// local to the location and clean, as filepath.Clean leaves it (no "." or ".."
// element, no trailing separator), with no control character; "" and "." are
// the location itself, so "./secret", "x/../secret" and "secret/" are refused
// though they name a directory. Each Add entry must be non-empty, must not
// start with "-", and must hold no control character and no whitespace.
func (r FetchRequest) Check() error {
	var errs []error
	if r.Ecosystem == "" {
		errs = append(errs, errors.New("agentworkspace: a fetch names no ecosystem"))
	}
	if r.Dir != "" && r.Dir != "." {
		switch {
		case !filepath.IsLocal(r.Dir):
			errs = append(errs, fmt.Errorf("agentworkspace: fetch directory %q is not local to the location", r.Dir))
		case filepath.Clean(r.Dir) != r.Dir:
			errs = append(errs, fmt.Errorf("agentworkspace: fetch directory %q is not clean", r.Dir))
		case strings.IndexFunc(r.Dir, unicode.IsControl) >= 0:
			errs = append(errs, fmt.Errorf("agentworkspace: fetch directory %q holds a control character", r.Dir))
		}
	}
	for _, a := range r.Add {
		switch {
		case a == "":
			errs = append(errs, errors.New("agentworkspace: a fetch adds an empty package"))
		case strings.HasPrefix(a, "-"):
			errs = append(errs, fmt.Errorf("agentworkspace: fetch package %q starts with -", a))
		case strings.IndexFunc(a, func(c rune) bool { return unicode.IsControl(c) || unicode.IsSpace(c) }) >= 0:
			errs = append(errs, fmt.Errorf("agentworkspace: fetch package %q holds a control character or whitespace", a))
		}
	}
	return errors.Join(errs...)
}

// FetchResult is what a fetch reports: whether it ran, and what it brought.
type FetchResult struct {
	// Ran is whether the fetch's commands ran.
	Ran bool `json:"ran"`
	// Failed is why the fetch did not land, and "" when it did.
	Failed string `json:"failed,omitempty"`
	// Exit is the exit code of the fetch's last command.
	Exit int `json:"exit"`
	// Output is the last bytes of the fetch's output, at most the fetch
	// package's MaxOutput.
	Output string `json:"output,omitempty"`
	// Files are the files the fetch brought, relative to the location. No
	// staging path is named.
	Files []string `json:"files,omitempty"`
	// Diffs are the unified diffs of the files the fetch brought, in the order
	// it brought them, each against the file's content at the start head. A
	// file the fetch brought that is unchanged from its start head has none.
	// See FileDiff for the caps.
	Diffs []FileDiff `json:"diffs,omitempty"`
	// Caches are one for each cache the request named, in the order it named them,
	// with what the fetch brought of it: Brought, Bytes, Incomplete and Notes are the
	// host's plan of the staged cache, and Err is why it was not brought (read-only,
	// removed or skipped in the place, or a failed in-place step). Caches are brought
	// only when the fetch landed; the first cache that fails stops the rest, and the
	// caches brought before it stay. Nothing is brought when the fetch failed first.
	Caches []FetchCache `json:"caches,omitempty"`
}

// FetchCache is what a fetch brought of one cache it staged into the place's
// cache, a shared or per-place directory the place mounts writable.
type FetchCache struct {
	// Name is the cache's name in its ecosystem.
	Name string `json:"name"`
	// Brought is the entries brought: files, directories and links.
	Brought int `json:"brought"`
	// Bytes is the total size of the files brought.
	Bytes int64 `json:"bytes,omitempty"`
	// Incomplete is whether something the fetch staged was left out, with the
	// reason in Notes: a name with a control character, a FIFO, a socket, a
	// device or a link that could not be read.
	Incomplete bool `json:"incomplete,omitempty"`
	// Notes say what was left out, in the order it was found.
	Notes []string `json:"notes,omitempty"`
	// Err is why the cache was not brought, "" when it was.
	Err string `json:"err,omitempty"`
}

// FileDiff is the difference a fetch made to one file it brought: a unified
// diff of the file against its content at the start head, relative to the
// location. Each diff is capped at 16 KiB, and a diff cut there ends with a line
// "[diff cut at N bytes]", N being the bytes shown. The diffs together are capped
// at 64 KiB: once one would pass that, it is not shown, and the last FileDiff has
// an empty Path and a Diff "[more diffs not shown: K files]", K being the files
// left out.
type FileDiff struct {
	// Path is the file's path, relative to the location; "" on the line that
	// counts the diffs not shown.
	Path string `json:"path"`
	// Diff is the unified diff, with control characters shown as escapes.
	Diff string `json:"diff"`
}

// Returned is what a return carries back: the repositories it landed or
// refused, what was dropped, and what needs a person's review. A Return
// may return a partial result beside an error, and it can be called again.
type Returned struct {
	// Repos are the repositories the return handled.
	Repos []ReturnedRepo `json:"repos,omitempty"`
	// Discards lists the files changed outside the repositories, which
	// are dropped.
	Discards DiscardList `json:"discards"`
	// LostWorktrees are the worktrees the return could not find, by path.
	LostWorktrees []string `json:"lost_worktrees,omitempty"`
	// Review lists what to look at before checking out or merging the
	// returned branch. Nothing is held back from landing.
	Review []ReviewItem `json:"review,omitempty"`
	// Notes are short notes on the return.
	Notes []string `json:"notes,omitempty"`
}

// ReturnedRepo is one repository's part of a return.
type ReturnedRepo struct {
	// Path is the repository's path relative to the location.
	Path string `json:"path"`
	// Branch is the branch the work landed on, as workspace/<id>/<branch>.
	Branch string `json:"branch,omitempty"`
	// Head is the commit the work landed at.
	Head string `json:"head,omitempty"`
	// Commits is the number of commits the return carried back.
	Commits int `json:"commits,omitempty"`
	// Err is why the repository did not land, and "" when it did.
	Err string `json:"err,omitempty"`
	// Retryable says whether Err is worth another Return.
	Retryable bool `json:"retryable,omitempty"`
	// Bundle is the host path of the kept bundle after a terminal Err.
	Bundle string `json:"bundle,omitempty"`
	// Clone is the host path of the kept clone when the repository's commit
	// or pack failed, or a ref of it was dropped (its Err is then empty), so
	// its uncommitted work or its refs are not lost. It is set whether or not
	// a bundle of earlier commits was kept.
	Clone string `json:"clone,omitempty"`
	// Tree is the tree oid of the head the return carried, as the host lists it from
	// the landed commit (a clone-mode return) or the held commit (a derived place's).
	// A clone-mode place that was not derived and found nothing new (no commit, no
	// change to the files) names the tree its files are, as the commit step computed
	// it under the ignore rules recorded at make: the start tree when they are as they
	// started (a place that began with uncommitted changes included), or the head's
	// tree when they were brought back to it. It is the name a plan run over the
	// unchanged place records, so a check that ran on it can be matched. It is empty
	// where no single head was carried and nothing is known of the files: one that did
	// not land, one whose return holds no head, an rw place, a derived place with no
	// work, and a place made before the commit step recorded the tree.
	Tree string `json:"tree,omitempty"`
	// Unnamed are the refs this return carried, landed or held, other than the head
	// Tree is of, as the host lists them: carried, and not covered by Tree. A branch
	// the agent committed in a linked worktree is one.
	Unnamed []string `json:"unnamed,omitempty"`
	// Held says the work is held by the maker for Bring and is not in the
	// person's repository. It is set for a derived place's return, whose Branch
	// is empty: nothing landed.
	Held bool `json:"held,omitempty"`
}

// DiscardList is the files changed outside the repositories, which a
// return drops.
type DiscardList struct {
	// Items are the discards, capped. Total says how many there are.
	Items []Discard `json:"items,omitempty"`
	// Total is the number of discards, which Items may not all list.
	Total int `json:"total,omitempty"`
	// Bytes is the size of all the discards together.
	Bytes int64 `json:"bytes,omitempty"`
}

// Discard is one file, directory or link a return drops.
type Discard struct {
	// Path is the discard's path relative to the location.
	Path string `json:"path"`
	// Size is the discard's size in bytes.
	Size int64 `json:"size,omitempty"`
	// Kind is file, dir, link, deleted or unreadable.
	Kind string `json:"kind"`
}

// ReviewItem is something to look at before checking out or merging the
// returned branch: a gitlink, a bare-repository layout, or a hook manager's
// config. Nothing is held back from landing.
type ReviewItem struct {
	// Path is the item's path relative to the location.
	Path string `json:"path"`
	// Reason says why it needs a review.
	Reason string `json:"reason"`
}

// PlaceStatus is a place's status: one entry for each repository it holds.
type PlaceStatus struct {
	// Repos are the status of each repository.
	Repos []RepoStatus `json:"repos,omitempty"`
}

// RepoStatus is one repository's status in a place.
type RepoStatus struct {
	// Path is the repository's path relative to the location.
	Path string `json:"path"`
	// Head is the repository's current commit.
	Head string `json:"head,omitempty"`
	// Branch is the current branch, and "" when detached.
	Branch string `json:"branch,omitempty"`
	// Dirty is the number of changed or untracked paths.
	Dirty int `json:"dirty,omitempty"`
	// Ahead is the number of commits past the start oid.
	Ahead int `json:"ahead,omitempty"`
}

// Swept is what a sweep did with one place it found: the place's ID, the
// action it took, and the error, if the action failed.
type Swept struct {
	// ID is the place's ID.
	ID string `json:"id"`
	// Action is what the sweep did: "unmade" (the place's Make did not finish,
	// so it was removed; or what a bring left of a derived place), "returned" (its container ran, or was gone and the
	// pack was rerun, so its work was returned), "abandoned" (an abandon began
	// and did not finish, so it was finished by abandoning), "kept" (it ended or
	// was abandoned with work kept, or it is a persistent place whose container
	// runs; nothing was done), "busy" (another holder
	// has its lock, or another process holds its container's lock, so nothing
	// was done) or "failed" (Err says why). A place the maker holds is not
	// listed. A returned place whose Err is set did not land every repository:
	// Err names those that did not, and the return itself did not fail.
	Action string `json:"action"`
	// Err is why the action failed, and "" when it did not.
	Err string `json:"err,omitempty"`
	// Returned is what the return or abandon a sweep ran carried back: its
	// repositories, discards, review items and notes. On a failed return it is
	// the partial result. It is nil for an action that ran neither.
	Returned *Returned `json:"returned,omitempty"`
	// Why says why the action was taken, when the sweep judged it: a derived place
	// that rests is kept until it is older than the maker's bound and then returned,
	// and one that holds returned work is kept that long and then landed (an action
	// "returned", or "kept" with Err when the landing failed). It also names what of an earlier version's derived
	// place could not be pinned. Empty when there is nothing to say.
	Why string `json:"why,omitempty"`
}

// Maker makes places over locations on the computer and carries their work
// back as git objects. The model is offered only Fetch; the other methods
// belong to the harness. Each method takes a context, and a cancelled
// context ends the work it started. The design is docs/checkout.md.
type Maker interface {
	// Make makes a place over the request's location. It refuses a request
	// that does not Check.
	Make(ctx context.Context, req MakeRequest) (Made, error)
	// Fetch brings files into the place id, as the request asks.
	Fetch(ctx context.Context, id string, req FetchRequest) (FetchResult, error)
	// Return carries the place id's work back. It returns the partial
	// result beside an error, and it can be called again. Every call first
	// stops the place's processes, so a call that is tried again stops them
	// again. A harness closes its own connection to the place before it calls
	// Return: nothing the place runs after Return starts is carried back. A
	// place Return has begun takes no Fetch.
	Return(ctx context.Context, id string) (Returned, error)
	// Discards lists the files the place id changed outside its
	// repositories, which a return drops.
	Discards(ctx context.Context, id string) (DiscardList, error)
	// Status reports the place id's repositories.
	Status(ctx context.Context, id string) (PlaceStatus, error)
	// Abandon ends the place id. It keeps what Return would keep for a
	// terminal repository (saved bundles and their pins, and the clone of a
	// repository whose commit or pack failed) and reports where in the
	// result.
	Abandon(ctx context.Context, id string) (Returned, error)
	// Sweep finds the places left behind and recovers or removes them. It
	// reports what it did with each.
	Sweep(ctx context.Context) ([]Swept, error)
}

// Deriver is an optional interface of a Maker: it makes a second place from a
// snapshot of a running place. A maker that does not offer it is still a Maker.
// The design is docs/derive.md.
type Deriver interface {
	// Derive makes a place from a snapshot of the running place from, as the
	// request narrows it. The source keeps running. It returns ErrNotDerivable
	// when the source cannot be derived from, ErrWider when the request asks
	// for more than the source has, and ErrTooManyPlaces past the maker's cap.
	Derive(ctx context.Context, from string, req DeriveRequest) (Made, error)
}

// RepoTree is the name of one repository's tree in a place: the tree oid of its
// work, over the tracked files and the untracked files the recorded ignore rules
// and the tracked .gitignore files do not exclude.
type RepoTree struct {
	// Path is the repository's path relative to the location, as Repo.Path.
	Path string `json:"path"`
	// Tree is the tree oid.
	Tree string `json:"tree"`
}

// TreeNamer is an optional interface of a Maker: it names a running place's tree.
// It is a read of the place's files: no snapshot or bundle is kept.
type TreeNamer interface {
	// Tree names the tree of the running place from, one RepoTree for each
	// repository, as it is now. The name depends on
	// the ignore rules the maker recorded when it made the place and on the tracked
	// .gitignore files, never on the place's own exclude file, so the place cannot
	// hide a file from it. A place made before rules were recorded is
	// ErrNoTreeName. A naming that takes longer than the maker's time bound is
	// ErrTreeTooLarge. Naming writes the objects of changed and untracked files into
	// the place's object store, which nothing collects; it writes no ref and leaves
	// the place's index alone.
	Tree(ctx context.Context, from string) ([]RepoTree, error)
}

// MaxPinPaths is the most paths one PinHas call takes.
const MaxPinPaths = 1000

// PinReader is an optional interface of a Maker: it reads what the pin of a running
// place holds, from the host, with no container.
type PinReader interface {
	// PinHas reports, for each of paths (relative to the location, slash-separated,
	// clean, with no ".." or .git element), whether a file exists at that path in the
	// pin of the running place from: the person's tree as it was when the place was
	// made. A regular file or a link is a file; a directory, a repository (a gitlink)
	// and an absent path are not. A path inside a nested repository is read from that
	// repository's own pin. At most MaxPinPaths paths a call; a path that is not valid
	// is an error. A place with no pin of the person's (resumed from a branch an agent
	// wrote, or made before pins) is ErrNoPin.
	PinHas(ctx context.Context, from string, paths []string) ([]bool, error)
}

// BringerAs is an optional interface of a Maker: Bring with the name the refs are
// written under chosen by the caller, so no name the maker holds for the derived place
// reaches the place it is brought into. Bringer.Bring is BringAs with the place's own id.
type BringerAs interface {
	// BringAs brings the work the returned derived place from holds into the running
	// place into, as branches brought/<as>/<branch>, and only there, and ends from: a
	// second bring of it is ErrPlaceGone, saying when and where the work went. as is
	// [a-z0-9][a-z0-9-]{0,31}. A branch of that name that the work does not contain is
	// never moved: the bring fails, and from holds its work as before. The result
	// names the branches written, with the oids the host listed.
	BringAs(ctx context.Context, into, from, as string) (Brought, error)
}

// PlanRunner is an optional interface of a Maker: it derives a place, runs a
// plan in it in two steps and unmakes it.
type PlanRunner interface {
	// Run snapshots the place from, runs the plan over the snapshot, and
	// returns exit statuses and the paths of the output files. It parses no
	// output. It refuses a plan that does not Check.
	Run(ctx context.Context, from string, plan Plan) (RunResult, error)
}

// Bringer is an optional interface of a Maker: it brings the branches a
// returned derived place holds into a running place.
type Bringer interface {
	// Bring writes the returned heads of the derived place from into the
	// running place into, as branches brought/<from>/, and ends from. Merging is
	// the agent's.
	Bring(ctx context.Context, into, from string) (Brought, error)
}

// PlanOut is the placeholder a plan's commands and environment may hold. The
// maker replaces it with a directory that is writable in the build step and
// read-only in the run step.
const PlanOut = "{out}"

var (
	// ErrNotDerivable is the error a Derive or a Run returns, wrapped with its
	// reason, when the source place cannot be derived from: it is in rw mode,
	// it is not running, or it was made before pins were kept. Test it with
	// errors.Is.
	ErrNotDerivable = errors.New("agentworkspace: place not derivable")
	// ErrNoPin is the error a Derive or a Run returns when a Restore or a
	// baseline is asked of a source that has no pin of the person's, such as a
	// place resumed with From.
	ErrNoPin = errors.New("agentworkspace: place has no pin of the person's")
	// ErrTooManyPlaces is the error Make, Derive and Run return when the maker
	// already holds as many places as its cap allows.
	ErrTooManyPlaces = errors.New("agentworkspace: too many places")
	// ErrNoTreeName is the error Tree returns, wrapped with its reason, for a place
	// made before the maker recorded ignore rules, which has no name for its tree.
	// Test it with errors.Is.
	ErrNoTreeName = errors.New("agentworkspace: place has no tree name")
	// ErrTreeTooLarge is the error Tree returns, wrapped with the repository, when
	// naming the tree takes longer than the maker's time bound (TreeTimeout). The
	// name is not what is too large: a slow disk or a busy place reaches it as well.
	ErrTreeTooLarge = errors.New("agentworkspace: naming the tree took longer than the time bound")
	// ErrWider is the error a Derive returns when its request asks for more than
	// the source has: a limit above the source's, or a network reaching hosts the
	// source's does not.
	ErrWider = errors.New("agentworkspace: request is wider than its source")
)

// DeriveRequest asks a Deriver for a place made from a snapshot of a running
// place. The derived place keeps the source's image, runtime, user and
// ecosystems and is always in clone mode.
type DeriveRequest struct {
	// Workdir is the directory the derived place starts in, relative to the
	// location, as MakeRequest.Workdir. "" keeps the source's.
	Workdir string `json:"workdir,omitempty"`
	// Limits are the resource limits of the derived place. Zero fields keep the
	// source's. A field above the source's is ErrWider.
	Limits MakeLimits `json:"limits"`
	// Network is the network of the derived place. Nil keeps the source's. A
	// network wider than the source's is ErrWider.
	Network *PlaceNetwork `json:"network,omitempty"`
	// Labels are labels the derived place's container carries.
	Labels map[string]string `json:"labels,omitempty"`
	// Group is the group the derived place joins, as MakeRequest.Group. Nil is none,
	// whatever the source is in: a group is joined only by asking.
	Group *PlaceGroup `json:"group,omitempty"`
	// Baseline names the cache the derived place's per-place caches lie over.
	// Nil means those caches start empty.
	Baseline *Baseline `json:"baseline,omitempty"`
	// WithoutServices gives a place derived from one that has services none. By default it
	// gets fresh instances of the same services (the same data and the same recorded image
	// ids, never the tag again), on a network of its own, started before its container and
	// ended with it. They count against the maker's cap on services, and a derive past it
	// is refused.
	WithoutServices bool `json:"without_services,omitempty"`
}

// Baseline names the cache a derived place's per-place caches lie over: the
// commands that fill them, run by the maker at the pin. Each command is a
// PlanCommand, with its Dir relative to the location, and none may hold PlanOut.
type Baseline struct {
	// Build are the commands that fill the caches, run in order at the pin.
	Build []PlanCommand `json:"build"`
}

// PlanCommand is one command of a plan: an argument list, never a shell line, with
// the directory it runs in and its environment. Argv and the values of Env may hold
// PlanOut, which the maker replaces; Dir may not.
type PlanCommand struct {
	// Argv is the program and its arguments. It is not empty, and its first element
	// is not.
	Argv []string `json:"argv"`
	// Dir is the directory the command runs in, relative to the location: every path
	// of a plan is, as Restore and Remove are. "" is the location itself.
	Dir string `json:"dir,omitempty"`
	// Env is the environment the command has beyond the place's, by name.
	Env map[string]string `json:"env,omitempty"`
}

// Plan is what a PlanRunner runs over a snapshot of a place: a build step, a
// run step and the layout of the tree they run over. Every path in it is relative
// to the location, the place's root as the person named it: a command's Dir, and
// the Restore and Remove patterns.
type Plan struct {
	// Baseline names the cache the per-place caches of the build step lie over.
	// Nil means they start empty.
	Baseline *Baseline `json:"baseline,omitempty"`
	// Build is step one, run in order in one container, and stopped at the first
	// command that exits non-zero. It may run project code (Rust's build.rs and
	// procedural macros, Node's build scripts), with no network. The step is one
	// trust unit with the tree and the caches writable: its code, or a process a
	// command leaves running, can change what later build commands see, though not
	// their output files or their exit statuses, and every process ends with the
	// step, before the run step.
	//
	// When the run step starts, also after a build that failed, the files Restore
	// named are the person's, and no file or link is at a literal path of Remove but
	// one of those files; what cannot be put so fails the run. Remove's other
	// patterns say only what the build starts without. All else is as the build left
	// it, dependencies, build output, the location outside every repository and each
	// clone's .git included, so a hostile build can still forge a pass.
	Build []PlanCommand `json:"build,omitempty"`
	// Run is step two, where project code runs, each command in a container of
	// its own. It holds at least one command.
	Run []PlanCommand `json:"run"`
	// Restore are path patterns laid over the tree from the pin.
	Restore []string `json:"restore,omitempty"`
	// Remove are path patterns removed from the tree.
	Remove []string `json:"remove,omitempty"`
	// TimeoutSeconds bounds both steps together. Zero is the maker's.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// MaxOutputBytes bounds each step's output, the commands' together. Zero is the
	// maker's.
	MaxOutputBytes int64 `json:"max_output_bytes,omitempty"`
	// Services are the names of services of the place the run is made from that the run
	// step uses, with the services they depend on. The run gets fresh instances of its
	// own, on a network of its own, started after the build step (which has none) and
	// before the run commands, and removed when the run ends, however it ends. The
	// place's own services are never the run's. A place with no services refuses a
	// non-empty list, and a name that is not one of the place's is refused.
	Services []string `json:"services,omitempty"`
}

// RunResult is what a PlanRunner reports: how each step ended and what the
// layout did to the tree.
type RunResult struct {
	// Build is how the build step ended.
	Build StepResult `json:"build"`
	// Run is how the run step ended.
	Run StepResult `json:"run"`
	// Restored are the paths laid over, as found at the pin.
	Restored []string `json:"restored,omitempty"`
	// Removed are the paths removed that were present.
	Removed []string `json:"removed,omitempty"`
	// Changed are the paths that differ from the pin and were not restored: a file
	// that matches a Restore pattern but that the pin does not hold is kept as the
	// place has it, and is listed here.
	Changed []string `json:"changed,omitempty"`
	// Unsplit is set when the plan gave no Build, so nothing was split.
	Unsplit bool `json:"unsplit,omitempty"`
	// NoPin is set when the source has no pin of the person's: nothing was
	// restored and there was no baseline.
	NoPin bool `json:"no_pin,omitempty"`
	// Notes say what the maker found, such as a baseline command that failed, or a
	// file of {out} that was not kept.
	Notes []string `json:"notes,omitempty"`
	// Trees is the tree the run was of, one for each repository, by the script Tree
	// uses, taken from the snapshot the run made. It is empty, with a note, for a place
	// made before trees had names.
	Trees []RepoTree `json:"trees,omitempty"`
	// Dir is the host path of the directory that keeps the run's output: one output
	// file for each command and, in out/, the regular files the plan left in {out}.
	// It lives until the place has had as many later runs as the maker keeps
	// (DockerOptions.MaxKeptRuns in checkout), or until the place ends.
	Dir string `json:"dir,omitempty"`
	// Services is each of the run's services as the run step left it, read before they
	// were removed: one that ended or was killed during the run shows it. Empty when the
	// plan names none.
	Services []ServiceStatus `json:"services,omitempty"`
}

// StepResult is how one step of a plan ended.
type StepResult struct {
	// Ran is whether the step ran.
	Ran bool `json:"ran,omitempty"`
	// Commands holds one result for each command of the step, in order. A command the
	// step did not start has Ran unset.
	Commands []CommandResult `json:"commands,omitempty"`
}

// CommandResult is how one command of a plan ended. Each command has an output
// file of its own, so what a command prints cannot change another's result. The
// output bound is the step's: every command's bytes count against it.
type CommandResult struct {
	// Ran is whether the command started. It is false for a command an earlier stop
	// of the step kept from starting (a build step stops at its first non-zero exit,
	// a timeout or the output bound ends a step), and for one after the step's
	// container ended, as when a command killed its first process; a note says so.
	Ran bool `json:"ran,omitempty"`
	// Exit is the exit status docker reports for the command (a run command's
	// container, or a build command's exec in the step's container). It is meaningful
	// only when Ran is set and neither TimedOut nor Overflow is.
	Exit int `json:"exit"`
	// Output is the host path of the command's output file, with standard output
	// and standard error in order. It is empty for a command that did not run.
	Output string `json:"output,omitempty"`
	// Bytes is the size of the output kept.
	Bytes int64 `json:"bytes,omitempty"`
	// Overflow is whether the step's output bound was passed in this command, which
	// was ended, and ended the step.
	Overflow bool `json:"overflow,omitempty"`
	// TimedOut is whether the plan's timeout ended this command, and the step.
	TimedOut bool `json:"timed_out,omitempty"`
}

// Brought is what a Bringer wrote into a running place.
type Brought struct {
	// Repos are the repositories that received refs.
	Repos []BroughtRepo `json:"repos,omitempty"`
}

// BroughtRepo is one repository's part of a Bring.
type BroughtRepo struct {
	// Path is the repository's path relative to the location, as Repo.Path.
	Path string `json:"path"`
	// Refs are the refs written in the place.
	Refs []BroughtRef `json:"refs,omitempty"`
}

// BroughtRef is one ref a Bring wrote.
type BroughtRef struct {
	// Name is the ref written in the place, refs/heads/brought/<from>/<branch>.
	Name string `json:"name"`
	// OID is the oid of the ref's head as the host listed it, not as the place
	// reports it.
	OID string `json:"oid"`
}

// Check reports every way b breaks the baseline rules, joined. It returns nil
// for a sound baseline. It must hold at least one command, and each command is
// held to the rules of a plan's (PlanCommand), with no PlanOut anywhere in it.
func (b Baseline) Check() error {
	var errs []error
	if len(b.Build) == 0 {
		errs = append(errs, errors.New("agentworkspace: a baseline has no command"))
	}
	for i, c := range b.Build {
		errs = append(errs, c.check(fmt.Sprintf("baseline command %d", i))...)
		if strings.Contains(strings.Join(c.Argv, "\n")+c.Dir, PlanOut) {
			errs = append(errs, fmt.Errorf("agentworkspace: baseline command %d holds %s, which only a plan's commands may", i, PlanOut))
		}
	}
	return errors.Join(errs...)
}

// Check reports every way r breaks the derive request rules, joined. It returns
// nil for a sound request. The workdir and the limits are held to the rules of
// MakeRequest.Check, a network must check as PlaceNetwork does, and a baseline
// must check as Baseline does.
func (r DeriveRequest) Check() error {
	var errs []error
	if r.Workdir != "" && (!filepath.IsLocal(r.Workdir) || filepath.Clean(r.Workdir) != r.Workdir) {
		errs = append(errs, fmt.Errorf("agentworkspace: workdir %q is not a local, clean path in the location", r.Workdir))
	}
	// The limits are checked by MakeRequest.Check, over a location that is sound.
	errs = append(errs, MakeRequest{Location: "/", Limits: r.Limits}.Check())
	if r.Network != nil {
		errs = append(errs, r.Network.check())
	}
	if r.Group != nil {
		errs = append(errs, r.Group.Check())
	}
	if r.Baseline != nil {
		errs = append(errs, r.Baseline.Check())
	}
	return errors.Join(errs...)
}

// Check reports every way p breaks the plan rules, joined. It returns nil for a
// sound plan. Run must hold at least one command. Each command of Build and Run
// must have an argument list whose first element is not empty and that holds no
// NUL, a Dir that is empty or a local, clean path (relative, no ".." element), and
// an Env whose names are non-empty with no "=" and no NUL, and whose values hold
// no NUL. A Baseline, when given, must check. The timeout and the output bound
// must not be negative. Each Restore and Remove pattern must be non-empty and
// of the grammar of RestorePattern (ParseRestore), which cannot name a path outside the
// location; a pattern in both lists is a fault. Check does not match patterns: that is
// done where the tree is, with RestorePattern.Matches.
func (p Plan) Check() error {
	var errs []error
	if len(p.Run) == 0 {
		errs = append(errs, errors.New("agentworkspace: a plan has no run command"))
	}
	for i, c := range p.Build {
		errs = append(errs, c.check(fmt.Sprintf("plan build command %d", i))...)
	}
	for i, c := range p.Run {
		errs = append(errs, c.check(fmt.Sprintf("plan run command %d", i))...)
	}
	if p.Baseline != nil {
		errs = append(errs, p.Baseline.Check())
	}
	if p.TimeoutSeconds < 0 {
		errs = append(errs, fmt.Errorf("agentworkspace: plan timeout_seconds %d is negative", p.TimeoutSeconds))
	}
	if p.MaxOutputBytes < 0 {
		errs = append(errs, fmt.Errorf("agentworkspace: plan max_output_bytes %d is negative", p.MaxOutputBytes))
	}
	seen := map[string]bool{}
	for _, n := range p.Services {
		if !serviceNamePattern.MatchString(n) {
			errs = append(errs, fmt.Errorf("agentworkspace: plan service name %q is not a service name", n))
		} else if seen[n] {
			errs = append(errs, fmt.Errorf("agentworkspace: plan names service %q twice", n))
		}
		seen[n] = true
	}
	restore := map[string]bool{}
	for _, pat := range p.Restore {
		restore[pat] = true
		if _, err := ParseRestore(pat); err != nil {
			errs = append(errs, fmt.Errorf("agentworkspace: plan restore pattern: %w", err))
		}
	}
	for _, pat := range p.Remove {
		if _, err := ParseRestore(pat); err != nil {
			errs = append(errs, fmt.Errorf("agentworkspace: plan remove pattern: %w", err))
		}
		if restore[pat] {
			errs = append(errs, fmt.Errorf("agentworkspace: plan pattern %q is both restored and removed", pat))
		}
	}
	return errors.Join(errs...)
}

// check reports the faults of one command, named by what.
func (c PlanCommand) check(what string) []error {
	var errs []error
	if len(c.Argv) == 0 || c.Argv[0] == "" {
		errs = append(errs, fmt.Errorf("agentworkspace: %s has no program", what))
	}
	for _, a := range c.Argv {
		if strings.ContainsRune(a, 0) {
			errs = append(errs, fmt.Errorf("agentworkspace: %s holds a NUL", what))
			break
		}
	}
	errs = append(errs, checkPlanDir(what, c.Dir)...)
	for name, v := range c.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(v, 0) {
			errs = append(errs, fmt.Errorf("agentworkspace: %s environment entry %q is not a name and a value", what, name))
		}
	}
	return errs
}

// checkPlanDir reports a directory that is not local and clean.
func checkPlanDir(what, dir string) []error {
	if dir != "" && (!filepath.IsLocal(dir) || filepath.Clean(dir) != dir) {
		return []error{fmt.Errorf("agentworkspace: %s dir %q is not a local, clean path in the location", what, dir)}
	}
	return nil
}
