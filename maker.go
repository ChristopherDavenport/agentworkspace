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
// must be a PlaceNetwork that checks (see PlaceNetwork).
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
	// so it was removed), "returned" (its container ran, or was gone and the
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
