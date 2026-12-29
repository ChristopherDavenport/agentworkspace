package checkout

// The docker maker. Make turns a location on the computer into a place: a
// clone of each repository the location holds, an overlay of the rest, and a
// container that runs them, with the place's work carried back as git objects
// later. Return is in return.go; the other calls of the Maker are in place.go.
// The design is docs/checkout.md; the mounts and their order are dax's
// internal/box PrepareClone (#283), ported here over container's Docker seam.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// placePrefix starts the name of every place's container; the place's id
// follows it.
const placePrefix = "agentworkspace-checkout-"

// clonesDir and overlaysDir are the directories under a place's state
// directory that hold its clones and its overlays' directories.
const (
	clonesDir   = "clones"
	overlaysDir = "overlays"
)

// offeringPath is where the workspace offering binary is mounted, read-only.
const offeringPath = "/usr/local/bin/workspace-offer"

// DefaultMaxPlaces is the most places a maker holds at once when
// DockerOptions.MaxPlaces is zero.
const DefaultMaxPlaces = 8

// DefaultMaxKeptRuns is how many runs' output a place keeps when
// DockerOptions.MaxKeptRuns is zero; KeptRuns reports the maker's value.
const DefaultMaxKeptRuns = 8

// defaultPlanTimeout is how long a Run may take when DockerOptions.PlanTimeout is
// zero.
const defaultPlanTimeout = 30 * time.Minute

// defaultMaxBundle is the largest bundle a return may write, in bytes. Return
// enforces it through DockerOptions.MaxBundle.
const defaultMaxBundle = 2 << 30

// defaultIngestTimeout bounds one cache's in-place step (IngestScript), which
// DockerOptions.IngestTimeout takes when it is zero.
const defaultIngestTimeout = 10 * time.Minute

// defaultLimits are the limits a request takes for each field it leaves zero,
// when DockerOptions.Limits does not name one: 2 CPUs, 4 GiB and 1024 processes.
var defaultLimits = agentworkspace.MakeLimits{CPUs: 2, MemoryBytes: 4 << 30, PIDs: 1024}

// overCeiling is the first limit in l that is over its ceiling in ceil, named
// with its value and the ceiling, in the order cpus, memory_bytes, pids. A zero
// ceiling is none. It returns "" when no limit is over.
func overCeiling(l, ceil agentworkspace.MakeLimits) string {
	switch {
	case ceil.CPUs > 0 && l.CPUs > ceil.CPUs:
		return fmt.Sprintf("limit cpus %v is over the ceiling %v", l.CPUs, ceil.CPUs)
	case ceil.MemoryBytes > 0 && l.MemoryBytes > ceil.MemoryBytes:
		return fmt.Sprintf("limit memory_bytes %d is over the ceiling %d", l.MemoryBytes, ceil.MemoryBytes)
	case ceil.PIDs > 0 && l.PIDs > ceil.PIDs:
		return fmt.Sprintf("limit pids %d is over the ceiling %d", l.PIDs, ceil.PIDs)
	}
	return ""
}

// The limits of a clone's ignored entries, as dax's prepare.go sets them: at
// most maxOverlays directories are overlays for the whole place, and a file
// is copied up to maxCopyFile bytes each and maxCopyTotal bytes together.
const (
	maxOverlays  = 64
	maxCopyFile  = 1 << 20
	maxCopyTotal = 64 << 20
)

// The writable memory mounts every place has, and the home directory HOME
// names. The root filesystem is read-only, so a place writes only to these,
// its clones and its overlays. The home directory is 1777, not 0700 owned by
// the place's user: container.Tmpfs names no owner, so docker makes the mount
// root's, and a 0700 directory would not be writable by the place's user.
const (
	placeHome = "/home/agent"
	tmpSize   = 1 << 30
	homeSize  = 512 << 20
)

// sleepScript prints the pid of the place's keep-alive sleep: the sleep
// process whose parent is PID 1, which the container runs with --init. It is
// plain sh, as the place's image need not have awk. Its last statement is an
// if, so the script exits 0 when the last process is not a sleep: an exit
// status of 1 would be refused as a failure. It sets its PATH first, as every
// script in a place does.
const sleepScript = placePath + `for p in /proc/[0-9]*; do read -r c < $p/comm 2>/dev/null || continue; [ "$c" = sleep ] || continue; set -- $(cat $p/stat 2>/dev/null); if [ "$4" = 1 ]; then echo ${p#/proc/}; fi; done`

// beforeClone runs before each clone is made, after the manifest records the
// clone's directory and before the clone exists. A test sets it to see the
// order.
var beforeClone = func(clone string) {}

// madeContainer is called with a place's container once Make has made it,
// before anything runs in it. A test sets it to keep the handle, since the
// container's lock is held by this process and Attach would not take it.
var madeContainer = func(*container.Container) {}

// DockerOptions configure a DockerMaker. The zero value of each field takes
// the default its comment names.
type DockerOptions struct {
	// StateDir holds each place's state: its manifest, clones and overlay
	// directories. Default: $XDG_STATE_HOME/agentworkspace/checkout, else
	// ~/.local/state/agentworkspace/checkout.
	StateDir string
	// LockDir holds the containers' locks, which container.New takes. Default:
	// container.DefaultLockDir().
	LockDir string
	// Networks are the network modes, none and allow, a request may name for its
	// place. A request for a mode not listed is refused before anything is written,
	// and a request that names no network takes none, which must then be listed.
	// Default: none alone.
	Networks []string
	// PlaceProxy is the egress sidecar an allow place's container goes through, as
	// container.Config.Proxy takes it. It is required when Networks names allow, and
	// refused otherwise. Default: none.
	PlaceProxy *container.ProxySidecar
	// Groups allows a request to put its place in a group (MakeRequest.Group), on a network
	// it shares with the other places this maker made for the same group. Off by default.
	Groups bool
	// User is the uid:gid, in decimal, the place's processes run as. Its uid must
	// be this process's own uid, since the clones are this process's files, and
	// neither its uid nor its gid may be 0: NewDocker refuses any other user.
	// Default: the uid and gid of this process, which NewDocker refuses when it
	// runs as root.
	User string
	// Runtime is the isolation runtime a request takes when it names none.
	// Default: runsc.
	Runtime agentworkspace.Runtime
	// Limits are the resource limits a request takes for each field it leaves
	// zero. Default: 2 CPUs, 4 GiB of memory and 1024 processes.
	Limits agentworkspace.MakeLimits
	// MaxLimits are the ceilings on the limits a request may ask for: a request
	// asking for more in a field is refused before anything is written. A zero
	// field is no ceiling, and the default Limits may not exceed a ceiling.
	// Default: none.
	MaxLimits agentworkspace.MakeLimits
	// Env are NAME=value entries added to every place's environment. An rw
	// place with a husky directory also has HUSKY=0, unless these set HUSKY.
	Env []string
	// Offering is a host path of a binary mounted read-only at
	// /usr/local/bin/workspace-offer in every place. Default: none.
	Offering string
	// MaxPlaces is the most places the maker's state directory may hold at once:
	// made, derived, and being made. Make and Derive past it fail with
	// ErrTooManyPlaces. Default: DefaultMaxPlaces; it may not be negative.
	MaxPlaces int
	// PlanTimeout is the longest a Run's two steps may take together, and what a
	// plan that names no timeout takes. Default: 30 minutes.
	PlanTimeout time.Duration
	// RestingMaxAge is how long a derived place that rests is kept before a Sweep
	// returns it, and how long returned work is held before a Sweep lands it. A
	// resting place's work reaches a branch in two sweeps, since its hold is dated
	// from when it began to rest. Default: 24 hours.
	RestingMaxAge time.Duration
	// MaxTombstones is how many records of ended derived places the maker keeps, and
	// TombstoneMaxAge how long. Defaults: 256 and 7 days.
	MaxTombstones   int
	TombstoneMaxAge time.Duration
	// TreeTimeout bounds one naming of a place's tree (Tree). Default: 30 seconds.
	TreeTimeout time.Duration
	// LooksSecret, when set, says which of a repository's ignored files and
	// directories clone mode leaves out of a place, each with a note. path is
	// relative to the repository, with no trailing slash. A directory left out
	// takes what git lists in it along; one in which git lists an entry left out
	// is not overlaid, and what else it lists there is copied or overlaid one by
	// one. It is asked only of what git lists as ignored: not of files inside a
	// directory that is ignored itself, untracked or tracked files, repositories
	// or what lies outside them. Default: nil, which leaves out nothing.
	LooksSecret func(path string) bool
	// MaxKeptRuns is how many runs' output a place keeps: when a run keeps its output,
	// the place's oldest kept runs beyond this many are removed. Default: 8.
	MaxKeptRuns int
	// MaxPlanOutput is the most output, in bytes, a baseline build keeps. A build
	// that passes it is ended and recorded as overflowing. Default: 64 MiB.
	MaxPlanOutput int64
	// BaselineMaxAge is how long a finished baseline that no place names is kept
	// before Sweep removes it. Default: 24 hours; a negative value is no wait.
	BaselineMaxAge time.Duration
	// MaxBundle is the largest bundle a return may write, in bytes, used by
	// Return. Default: 2 GiB.
	MaxBundle int64
	// IngestTimeout bounds the in-place step that brings one staged cache into a
	// place, a fetch's last step before its after-fetch steps. Default: 10 minutes.
	IngestTimeout time.Duration
	// Docker is the seam that runs the docker CLI. Default: the real CLI,
	// container.CLI{}.
	Docker container.Docker
	// Git runs the host's git. Default: NewGit().
	Git *Git
	// Ecosystems are the languages the maker's config names. A request names
	// some of them by Name; Make records each one with the hosts its fetch may
	// reach, and Fetch brings files for it. Each fetch's walk skips the
	// directories that all of them name (ecosystem.Dirs); a name that is not one
	// path element is refused. Default: none, so a request that names an
	// ecosystem is refused.
	Ecosystems []ecosystem.Ecosystem
	// FetchRunner runs a fetch's commands. Default: a container.FetchRunner over
	// Docker, in the place's image, runtime, user and limits, reaching only the
	// fetch's hosts through FetchProxy.
	FetchRunner fetch.Runner
	// FetchProxy is the egress sidecar the default FetchRunner's commands reach
	// their hosts through, as container.Config.Proxy takes it. Default: none, so
	// the default runner refuses a fetch that names a host.
	FetchProxy *container.ProxySidecar
	// Services are what the maker allows of a request's services: the caps, the images
	// (none unless listed), the bounds. Default: no image allowed, so a request that
	// names services is refused.
	Services ServiceOptions
	// ResolveCache resolves an ecosystem cache's host directory, as
	// ecosystem.ResolveCacheDir does. Make calls it for each cache of the
	// ecosystems a request names. Default: ecosystem.ResolveCacheDir; a test gives
	// its own.
	ResolveCache func(context.Context, ecosystem.Cache, ecosystem.ResolveOptions) (ecosystem.CacheLocation, error)
}

// DockerMaker makes places with the docker seam in its options. Make calls for
// different places may run at once: each place has its own state directory
// and lock. A made place stays live in the maker, holding its lock and its
// container, until Return or Abandon ends it.
type DockerMaker struct {
	o DockerOptions
	// dirs are the directory names of all of o.Ecosystems (ecosystemDirs), which
	// every fetch's walk takes.
	dirs ecosystem.Dirs

	// mu guards live and turns.
	mu sync.Mutex
	// live holds the places this maker holds, by id: each made place, and each
	// one a later call took over from its state directory.
	live map[string]*livePlace
	// turns holds the turn of each place that a call holds or waits for, by id.
	turns map[string]*placeTurn
	// runs holds the cancel func of each Run in progress on a place, by the place's
	// id, and ending the places that are being ended. Ending a place marks it, then
	// cancels its runs (cancelRuns); a run that starts on a marked place is refused.
	runs   map[string]map[int]context.CancelFunc
	runSeq int
	ending map[string]int
	// svc holds the services of each place that has some, by place id, and svcHeld how many
	// services this maker holds, which MaxHeld bounds. Both are guarded by mu.
	svc     map[string]*container.ServiceEnv
	svcHeld int
	// groupScope tells this maker's groups from another's of the same name.
	groupScope string
}

// markEnding marks the place id as being ended, so no run starts on it until the
// returned func clears the mark. The end path clears it on every exit.
func (m *DockerMaker) markEnding(id string) func() {
	m.mu.Lock()
	if m.ending == nil {
		m.ending = map[string]int{}
	}
	m.ending[id]++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.ending[id]--; m.ending[id] <= 0 {
			delete(m.ending, id)
		}
	}
}

// registerRun records a Run in progress on the place from, so ending the place can
// cancel it. It refuses a place that is being ended, with an error saying so, and
// otherwise returns the func that forgets the run. The mark and the registration
// are under one lock, so a run is either cancelled by the end or refused by it.
func (m *DockerMaker) registerRun(from string, cancel context.CancelFunc) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ending[from] > 0 {
		return nil, fmt.Errorf("checkout: place %s is ending, so no run starts on it", from)
	}
	if m.runs == nil {
		m.runs = map[string]map[int]context.CancelFunc{}
	}
	if m.runs[from] == nil {
		m.runs[from] = map[int]context.CancelFunc{}
	}
	m.runSeq++
	n := m.runSeq
	m.runs[from][n] = cancel
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.runs[from], n)
		if len(m.runs[from]) == 0 {
			delete(m.runs, from)
		}
	}, nil
}

// cancelRuns cancels this maker's Runs on the place id. A place is held by one
// process (its directory's lock), so every run on it is this maker's. The caller
// has marked the place (markEnding) and then takes the run turn (runTurnKey) before
// the place's turn, which waits until they have ended.
func (m *DockerMaker) cancelRuns(id string) {
	m.mu.Lock()
	var cancels []context.CancelFunc
	for _, c := range m.runs[id] {
		cancels = append(cancels, c)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// runTurnKey is the key of the turn that serialises the Runs on the place id.
//
// Lock order, everywhere: the run turn (runTurnKey) first, then the place's turn
// (takeTurn), then the state directory's lock (lockStateWait). Run takes the run
// turn and, inside it, the place's turn for the snapshot and the run counter, and
// the state lock for its directory. Return, Abandon and Sweep of a place cancel its
// runs, take the run turn, and then the place's turn, so a run is gone, or waited
// for, before the place ends and nothing writes its directory after. No call holds
// the turns of two places: a Derive gives the source's back before it makes
// anything. A baseline is built holding none of them but the run turn.
func runTurnKey(id string) string { return "run:" + id }

// placeIDPattern is the form of a place id: the twelve lowercase hex digits
// newPlaceID makes. A place's directory and its names are built from the id, so
// one that is not this form is refused before any path is made from it.
var placeIDPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// livePlace is a place a maker holds: its container, which Attach or Make
// locked, and the lock of its state directory. Both are held until the place
// ends, when Return or Abandon closes the container and releases the lock.
type livePlace struct {
	c    *container.Container
	lock *Lock
	// ended is whether this maker closed the container. The place then has none
	// to stop, and a return that runs again packs in fresh containers.
	ended bool
}

// The docker maker is a Maker.
var (
	_ agentworkspace.Maker      = (*DockerMaker)(nil)
	_ agentworkspace.Deriver    = (*DockerMaker)(nil)
	_ agentworkspace.PlanRunner = (*DockerMaker)(nil)
)

// NewDocker resolves the options' defaults and returns the maker. The
// directories it names must be absolute; the others are checked when a place
// is made.
func NewDocker(opts DockerOptions) (*DockerMaker, error) {
	if opts.StateDir == "" {
		dir, err := defaultStateDir()
		if err != nil {
			return nil, err
		}
		opts.StateDir = dir
	}
	if opts.LockDir == "" {
		dir, err := container.DefaultLockDir()
		if err != nil {
			return nil, fmt.Errorf("checkout: %w", err)
		}
		opts.LockDir = dir
	}
	for _, dir := range []string{opts.StateDir, opts.LockDir} {
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("checkout: directory %q is not absolute", dir)
		}
	}
	opts.StateDir = filepath.Clean(opts.StateDir)
	opts.LockDir = filepath.Clean(opts.LockDir)
	if opts.Offering != "" && !filepath.IsAbs(opts.Offering) {
		return nil, fmt.Errorf("checkout: offering %q is not absolute", opts.Offering)
	}
	if opts.MaxBundle < 0 {
		return nil, fmt.Errorf("checkout: max bundle %d is negative", opts.MaxBundle)
	}
	if opts.RestingMaxAge < 0 || opts.MaxTombstones < 0 || opts.TombstoneMaxAge < 0 {
		return nil, errors.New("checkout: the resting age and the tombstone bounds may not be negative")
	}
	if opts.RestingMaxAge == 0 {
		opts.RestingMaxAge = DefaultRestingMaxAge
	}
	if opts.MaxTombstones == 0 {
		opts.MaxTombstones = DefaultMaxTombstones
	}
	if opts.TombstoneMaxAge == 0 {
		opts.TombstoneMaxAge = DefaultTombstoneMaxAge
	}
	if opts.TreeTimeout < 0 {
		return nil, fmt.Errorf("checkout: tree timeout %v is negative", opts.TreeTimeout)
	}
	if opts.TreeTimeout == 0 {
		opts.TreeTimeout = 30 * time.Second
	}
	if opts.MaxKeptRuns < 0 {
		return nil, fmt.Errorf("checkout: max kept runs %d is negative", opts.MaxKeptRuns)
	}
	if opts.MaxKeptRuns == 0 {
		opts.MaxKeptRuns = DefaultMaxKeptRuns
	}
	if opts.PlanTimeout < 0 {
		return nil, fmt.Errorf("checkout: plan timeout %v is negative", opts.PlanTimeout)
	}
	if opts.PlanTimeout == 0 {
		opts.PlanTimeout = defaultPlanTimeout
	}
	if opts.MaxPlanOutput < 0 {
		return nil, fmt.Errorf("checkout: max plan output %d is negative", opts.MaxPlanOutput)
	}
	if opts.MaxPlanOutput == 0 {
		opts.MaxPlanOutput = defaultMaxPlanOutput
	}
	if opts.BaselineMaxAge == 0 {
		opts.BaselineMaxAge = defaultBaselineMaxAge
	}
	if opts.MaxPlaces < 0 {
		return nil, fmt.Errorf("checkout: max places %d is negative", opts.MaxPlaces)
	}
	if opts.MaxPlaces == 0 {
		opts.MaxPlaces = DefaultMaxPlaces
	}
	if opts.Services.MaxHeld < 0 || opts.Services.ReadyWithin < 0 || opts.Services.VolumeBytes < 0 {
		return nil, errors.New("checkout: the services' bounds may not be negative")
	}
	if opts.Services.ReadyWithin > container.MaxServiceReadyWithin {
		return nil, fmt.Errorf("checkout: the services' ReadyWithin %s is over %s", opts.Services.ReadyWithin, container.MaxServiceReadyWithin)
	}
	if opts.Services.MaxHeld == 0 {
		opts.Services.MaxHeld = DefaultMaxHeldServices
	}
	opts.Services.Caps.Images = slices.Clone(opts.Services.Caps.Images)
	if opts.IngestTimeout < 0 {
		return nil, fmt.Errorf("checkout: ingest timeout %v is negative", opts.IngestTimeout)
	}
	if len(opts.Ecosystems) > 0 && opts.FetchRunner == nil && opts.FetchProxy == nil {
		return nil, errors.New("checkout: ecosystems need a FetchRunner or a FetchProxy, or no fetch could reach its hosts")
	}
	if len(opts.Networks) == 0 {
		opts.Networks = []string{string(container.NetworkNone)}
	}
	listedNet := map[string]bool{}
	for _, n := range opts.Networks {
		switch container.NetworkMode(n) {
		case container.NetworkNone, container.NetworkAllow:
		default:
			return nil, fmt.Errorf("checkout: network %q is not none or allow", n)
		}
		if listedNet[n] {
			return nil, fmt.Errorf("checkout: network %q is listed twice", n)
		}
		listedNet[n] = true
	}
	switch {
	case listedNet[string(container.NetworkAllow)] && opts.PlaceProxy == nil:
		return nil, errors.New("checkout: network allow needs a PlaceProxy, or no place could reach its hosts")
	case !listedNet[string(container.NetworkAllow)] && opts.PlaceProxy != nil:
		return nil, errors.New("checkout: a PlaceProxy is for network allow, which the networks do not list")
	}
	if opts.User == "" {
		if os.Getuid() == 0 {
			return nil, errors.New("checkout: this process runs as root, which a place may not: set DockerOptions.User to a non-root uid:gid")
		}
		opts.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	}
	if err := checkUser(opts.User); err != nil {
		return nil, err
	}
	// The clones are this process's files, so the place must run as its uid.
	uid, _, _ := strings.Cut(opts.User, ":")
	if n, _ := strconv.ParseUint(uid, 10, 32); n != uint64(os.Getuid()) {
		return nil, fmt.Errorf("checkout: user %q is uid %d, but this process is uid %d: the clones would not be writable by this process", opts.User, n, os.Getuid())
	}
	switch {
	case opts.Runtime == "":
		opts.Runtime = agentworkspace.RuntimeRunsc
	case agentworkspace.RuntimeFamily(string(opts.Runtime)) == "":
		return nil, fmt.Errorf("checkout: runtime %q is not a runc, runsc or kata runtime name", opts.Runtime)
	}
	if opts.Limits.CPUs == 0 {
		opts.Limits.CPUs = defaultLimits.CPUs
	}
	if opts.Limits.MemoryBytes == 0 {
		opts.Limits.MemoryBytes = defaultLimits.MemoryBytes
	}
	if opts.Limits.PIDs == 0 {
		opts.Limits.PIDs = defaultLimits.PIDs
	}
	if !(opts.Limits.CPUs > 0) || math.IsInf(opts.Limits.CPUs, 0) || opts.Limits.MemoryBytes < 0 || opts.Limits.PIDs < 0 {
		return nil, fmt.Errorf("checkout: limits cpus %v, memory %d bytes and pids %d are not positive", opts.Limits.CPUs, opts.Limits.MemoryBytes, opts.Limits.PIDs)
	}
	if !(opts.MaxLimits.CPUs >= 0) || math.IsInf(opts.MaxLimits.CPUs, 0) || opts.MaxLimits.MemoryBytes < 0 || opts.MaxLimits.PIDs < 0 {
		return nil, fmt.Errorf("checkout: ceilings cpus %v, memory %d bytes and pids %d are negative or not finite", opts.MaxLimits.CPUs, opts.MaxLimits.MemoryBytes, opts.MaxLimits.PIDs)
	}
	if over := overCeiling(opts.Limits, opts.MaxLimits); over != "" {
		return nil, fmt.Errorf("checkout: the default limits: %s; lower the default or raise the ceiling", over)
	}
	if opts.MaxBundle == 0 {
		opts.MaxBundle = defaultMaxBundle
	}
	if opts.IngestTimeout == 0 {
		opts.IngestTimeout = defaultIngestTimeout
	}
	if opts.Docker == nil {
		opts.Docker = container.CLI{}
	}
	if opts.ResolveCache == nil {
		opts.ResolveCache = ecosystem.ResolveCacheDir
	}
	if opts.Git == nil {
		g, err := NewGit()
		if err != nil {
			return nil, err
		}
		opts.Git = g
	}
	seen := map[string]bool{}
	for _, e := range opts.Ecosystems {
		switch {
		case e == nil:
			return nil, errors.New("checkout: an ecosystem is nil")
		case e.Name() == "":
			return nil, errors.New("checkout: an ecosystem has no name")
		case seen[e.Name()]:
			return nil, fmt.Errorf("checkout: ecosystem %q is listed twice", e.Name())
		}
		seen[e.Name()] = true
	}
	dirs, err := ecosystemDirs(opts.Ecosystems)
	if err != nil {
		return nil, err
	}
	opts.Ecosystems = slices.Clone(opts.Ecosystems)
	opts.Env = slices.Clone(opts.Env)
	opts.Networks = slices.Clone(opts.Networks)
	scope, err := newPlaceID()
	if err != nil {
		return nil, err
	}
	return &DockerMaker{o: opts, dirs: dirs, groupScope: scope}, nil
}

// ecosystemDirs joins the directory names of all the ecosystems, each once and
// sorted. A fetch of one language walks a project that may hold what another's
// tools filled, so every fetch takes them all. A name that is not one path
// element is refused: the walk compares names, so it would skip nothing.
func ecosystemDirs(ecos []ecosystem.Ecosystem) (ecosystem.Dirs, error) {
	var out ecosystem.Dirs
	for _, e := range ecos {
		d := e.Dirs()
		for _, name := range slices.Concat(d.Never, d.OnlyTracked) {
			if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
				return ecosystem.Dirs{}, fmt.Errorf("checkout: ecosystem %q: directory %q is not the name of one directory", e.Name(), name)
			}
		}
		out.Never = append(out.Never, d.Never...)
		out.OnlyTracked = append(out.OnlyTracked, d.OnlyTracked...)
	}
	slices.Sort(out.Never)
	slices.Sort(out.OnlyTracked)
	out.Never = slices.Compact(out.Never)
	out.OnlyTracked = slices.Compact(out.OnlyTracked)
	return out, nil
}

// checkUser refuses a user that is not uid:gid in decimal, or whose uid or gid
// is 0: a place's processes may not run as root, and a container refuses it.
func checkUser(user string) error {
	uid, gid, ok := strings.Cut(user, ":")
	u, uerr := strconv.ParseUint(uid, 10, 32)
	g, gerr := strconv.ParseUint(gid, 10, 32)
	if !ok || uerr != nil || gerr != nil {
		return fmt.Errorf("checkout: user %q is not uid:gid, in decimal", user)
	}
	switch {
	case u == 0:
		return fmt.Errorf("checkout: user %q is uid 0, root, which a place may not run as", user)
	case g == 0:
		return fmt.Errorf("checkout: user %q is gid 0, root's group, which a place may not run as", user)
	}
	return nil
}

// defaultStateDir is $XDG_STATE_HOME/agentworkspace/checkout when that is an
// absolute path, else ~/.local/state/agentworkspace/checkout, as the XDG base
// directory specification says.
func defaultStateDir() (string, error) {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" && filepath.IsAbs(v) {
		return filepath.Join(v, "agentworkspace", "checkout"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("checkout: no state directory: %w; give StateDir", err)
	}
	return filepath.Join(home, ".local", "state", "agentworkspace", "checkout"), nil
}

// Make makes a place over the request's location and starts it in a container.
// The request's image must already be on this host: the harness pulls or builds
// it before Make, and Make never pulls one. An image the host does not hold is
// refused before anything is made.
// It refuses a request that names ecosystems or no image, or that does not
// Check; a location or workdir that is not a directory; a location that is,
// holds or lies in the state or lock directory; a location that overlaps an
// un-ended rw place's, or an rw location that overlaps any un-ended place's
// (rwOverlap); a docker endpoint that is not
// this machine's socket; and a docker that cannot mount overlays. It returns the place's id,
// descriptor, place statement and repositories. On any error after the place's
// directory is made, what was made is unmade (the container, the overlay
// volumes, the pins, the clones), and the returned error says what failed.
func (m *DockerMaker) Make(ctx context.Context, req agentworkspace.MakeRequest) (made agentworkspace.Made, err error) {
	// What this maker cannot serve, or cannot start without, is refused before
	// anything is made: a place needs an image, and each ecosystem must be one
	// the maker's config names and can fetch with.
	if req.Image == "" {
		return agentworkspace.Made{}, errors.New("checkout: the request names no image")
	}
	if req.Mode == "" {
		req.Mode = agentworkspace.ModeClone
	}
	if cerr := req.Check(); cerr != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the request is refused: %w", cerr)
	}
	netw, err := m.placeNetwork(req.Network)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	hosts, err := m.fetchHostsFor(req.Ecosystems)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	// A zero runtime or limit takes the maker's, so the place statement and the
	// container carry what the place runs with.
	if req.Runtime == "" {
		req.Runtime = m.o.Runtime
	}
	group, err := m.placeGroup(req.Group, req.Runtime)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if req.Limits.CPUs == 0 {
		req.Limits.CPUs = m.o.Limits.CPUs
	}
	if req.Limits.MemoryBytes == 0 {
		req.Limits.MemoryBytes = m.o.Limits.MemoryBytes
	}
	if req.Limits.PIDs == 0 {
		req.Limits.PIDs = m.o.Limits.PIDs
	}
	// The ceilings are checked on the limits the place would run with, before
	// anything is written.
	if over := overCeiling(req.Limits, m.o.MaxLimits); over != "" {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the request is refused: %s", over)
	}

	// Step 2: the location, the directories it must stay clear of, and the
	// checks that need no place.
	location, err := filepath.EvalSymlinks(req.Location)
	if err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: location %s: %w", req.Location, err)
	}
	if fi, serr := os.Stat(location); serr != nil || !fi.IsDir() {
		return agentworkspace.Made{}, fmt.Errorf("checkout: location %s is not a directory", location)
	}
	// The place starts in the workdir, so it must be a directory of the location.
	if fi, serr := os.Stat(filepath.Join(location, req.Workdir)); serr != nil || !fi.IsDir() {
		return agentworkspace.Made{}, fmt.Errorf("checkout: workdir %q is not a directory of the location %s", req.Workdir, location)
	}
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	for _, d := range []struct{ kind, path string }{{"state", stateDir}, {"lock", lockDir}} {
		if overlaps(location, d.path) {
			return agentworkspace.Made{}, fmt.Errorf("checkout: location %s overlaps the %s directory %s: choose a location apart from it", location, d.kind, d.path)
		}
	}
	// The state directory's lock is held from the overlap check until this place's
	// manifest, with its location and mode, is written: a Make over the same tree
	// that ran meanwhile would pass the check too. It is released there, and on any
	// other return by the defer. Nothing taken under it takes it again.
	stateLock, err := lockStateWait(ctx, stateDir)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	defer func() { err = errors.Join(err, stateLock.Unlock()) }()
	if err := m.checkCap(stateDir); err != nil {
		return agentworkspace.Made{}, err
	}
	// One rw place per tree: an rw location may not overlap any un-ended place, and
	// no location may overlap an un-ended rw place (rwOverlap).
	if err := m.rwOverlap(ctx, stateDir, location, req.Mode == agentworkspace.ModeRW, req.Persistent); err != nil {
		return agentworkspace.Made{}, err
	}
	if err := container.CheckLocalEndpoint(ctx, m.o.Docker); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: %w", err)
	}
	if err := container.CheckSource(ctx, location, lockDir); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: location %s: %w", location, err)
	}
	// An rw place has no overlays, so the overlay checks are clone mode's alone.
	if req.Mode != agentworkspace.ModeRW {
		if err := CheckOverlayPath(location); err != nil {
			return agentworkspace.Made{}, err
		}
		if err := CheckOverlayPath(stateDir); err != nil {
			return agentworkspace.Made{}, err
		}
		if err := CheckOverlayHost(ctx, m.o.Docker); err != nil {
			return agentworkspace.Made{}, err
		}
	}
	// The image's content id is read before anything is made, and recorded in the
	// manifest with the first write: a wipe of an overlay after a crash runs through
	// it, and it is not known once the container exists.
	imageID, err := container.ImageDigest(ctx, m.o.Docker, req.Image)
	if err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the image %s: %w", req.Image, err)
	}
	svcPlan, err := m.prepareServices(ctx, req)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	defer func() {
		if err != nil {
			m.releaseServices(svcPlan)
		}
	}()
	if req.Mode == agentworkspace.ModeRW {
		return m.makeRW(ctx, req, location, stateDir, lockDir, imageID, hosts, netw, stateLock, svcPlan)
	}

	// Step 3: the place's id and directory, its lock, and the manifest, written
	// before anything else is made.
	id, err := newPlaceID()
	if err != nil {
		return agentworkspace.Made{}, err
	}
	dir := filepath.Join(stateDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: place directory: %w", err)
	}
	lock, err := LockDir(dir)
	if err != nil {
		os.Remove(dir)
		return agentworkspace.Made{}, err
	}
	name := placePrefix + id
	st := &makeState{id: id, name: name, image: imageID, dir: dir, overlays: filepath.Join(dir, overlaysDir)}
	// A made place keeps its lock and its container in the maker, so the
	// container's lock is not left to the garbage collector. A failed Make
	// releases both.
	kept := false
	defer func() {
		if err != nil {
			made = agentworkspace.Made{}
			err = errors.Join(err, m.unmake(context.WithoutCancel(ctx), st))
		}
		if !kept {
			err = errors.Join(err, lock.Unlock())
		}
	}()
	// Only the PATH is read, by the image's content id. A place with no ecosystem
	// needs it too: ExecArgv's commands and a plan's baseline run with it.
	imagePath, err := imagePATH(ctx, m.o.Docker, imageID)
	if err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the image %s: %w", req.Image, err)
	}
	tmpfs := placeTmpfs()
	if err = WriteManifest(dir, Manifest{
		ID:            id,
		Location:      location,
		Persistent:    req.Persistent,
		ContainerName: name,
		ImageID:       imageID,
		ImagePath:     imagePath,
		Runtime:       req.Runtime,
		User:          m.o.User,
		Limits:        req.Limits,
		Tmpfs:         tmpfs,
		Ecosystems:    slices.Clone(req.Ecosystems),
		FetchHosts:    hosts,
		Network:       placeNetworkRecord(netw),
		Services:      svcPlan.manifest(),
		Group:         group,
	}); err != nil {
		return agentworkspace.Made{}, err
	}
	if err = stateLock.Unlock(); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 4: the walk, and each resume branch checked against its repository
	// before anything is cloned.
	tree, err := Walk(ctx, m.o.Git, location)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	resume := map[string]string{}
	for _, f := range req.From {
		if _, dup := resume[f.Path]; dup {
			return agentworkspace.Made{}, fmt.Errorf("checkout: resume at %q is given twice: a repository takes one resume branch", f.Path)
		}
		i := slices.IndexFunc(tree.Repos, func(r agentworkspace.Repo) bool { return r.Path == f.Path })
		if i < 0 {
			return agentworkspace.Made{}, fmt.Errorf("checkout: resume at %q: the location holds no repository there", f.Path)
		}
		if tree.Repos[i].Unclonable != "" {
			return agentworkspace.Made{}, fmt.Errorf("checkout: resume at %q: %s", f.Path, tree.Repos[i].Unclonable)
		}
		if _, err = ResolveFrom(ctx, m.o.Git, filepath.Join(location, f.Path), f.Branch); err != nil {
			return agentworkspace.Made{}, err
		}
		resume[f.Path] = f.Branch
	}

	// Step 5: the clones, in walk order. Each one is in the manifest before it
	// is made, so a crash in the middle is unmade.
	works := make([]repoWork, len(tree.Repos))
	rcs := make([]ManifestRepo, len(tree.Repos))
	taken := map[string]bool{}
	slots := &ObjectSlots{}
	repoPaths := map[string]bool{} // every repository's host path, clonable or not
	for _, r := range tree.Repos {
		repoPaths[filepath.Join(location, r.Path)] = true
	}
	var notes []string
	left := map[int]bool{} // repositories a start holds a file or a link in the way of, by index
	for i, r := range tree.Repos {
		if r.Unclonable != "" {
			continue
		}
		abs := filepath.Join(location, r.Path)
		clone := filepath.Join(dir, clonesDir, CloneDirName(abs, taken))
		if err = UpdateManifest(dir, func(mf *Manifest) {
			mf.Repos = append(mf.Repos, ManifestRepo{Path: abs, Clone: clone})
		}); err != nil {
			return agentworkspace.Made{}, err
		}
		beforeClone(clone)
		from := resume[r.Path]
		rc, cerr := Clone(ctx, m.o.Git, id, abs, clone, slots, from)
		if cerr != nil {
			return agentworkspace.Made{}, cerr
		}
		st.cloned = append(st.cloned, abs)
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for j := range mf.Repos {
				if mf.Repos[j].Clone == clone {
					mf.Repos[j] = rc
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
		rcs[i] = rc
		works[i] = repoWork{abs: abs, clone: clone}
		if from != "" {
			notes = append(notes, fmt.Sprintf("%s: starts from %s", relTo(location, abs), from))
		}

		// The repositories inside this one are excluded from its git status,
		// and their mount points made in it, so docker makes none as root. The
		// mount point is made without following a link: where the place's start
		// holds a file or a link in the way, that repository is left out of the
		// place, with a note.
		for j, o := range tree.Repos {
			inner := filepath.Join(location, o.Path)
			if inner == abs || !contains(abs, inner) {
				continue
			}
			rel, rerr := filepath.Rel(abs, inner)
			if rerr != nil {
				return agentworkspace.Made{}, rerr
			}
			blocker, merr := makeRealDirs(clone, rel)
			if merr != nil {
				return agentworkspace.Made{}, merr
			}
			if blocker != "" {
				at := filepath.Join(abs, blocker)
				notes = append(notes, blockedNote(location, inner, at, "in the place"))
				tree.Repos[j].Unclonable = blockedWhy(location, at)
				left[j] = true
				continue
			}
			if err = excludeInClone(clone, rel); err != nil {
				return agentworkspace.Made{}, err
			}
		}

		// The ignored entries of the repository, in path order, with what each
		// is (its Lstat), as the overlays and copies below read them.
		listed, lerr := m.o.Git.Run(ctx, abs, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
		if lerr != nil {
			return agentworkspace.Made{}, lerr
		}
		var entries []string
		for _, e := range strings.Split(string(listed), "\x00") {
			if e != "" {
				entries = append(entries, e)
			}
		}
		slices.SortFunc(entries, func(a, b string) int {
			return strings.Compare(strings.TrimSuffix(a, "/"), strings.TrimSuffix(b, "/"))
		})
		infos := make([]fs.FileInfo, len(entries))
		for j, e := range entries {
			fi, serr := os.Lstat(filepath.Join(abs, strings.TrimSuffix(e, "/")))
			if serr != nil {
				return agentworkspace.Made{}, serr
			}
			infos[j] = fi
		}
		works[i].entries, works[i].infos = entries, infos
	}

	// Step 5a: the start trees, now that every clone exists. A nested clone is
	// mounted at its path in its superproject's clone, so the superproject's
	// add -A in the place sees the nested clone's HEAD.
	if err = m.refreshStartTrees(ctx, dir, location, tree.Repos, works, rcs); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 5b: the pin of each clone: a host-only repository that holds its start
	// tree. Host git runs in the clones here, as it did to make them, because
	// no container has started yet.
	for i, r := range tree.Repos {
		if r.Unclonable != "" {
			continue
		}
		if err = makePin(ctx, m.o.Git, pinPathOf(dir, works[i].clone), rcs[i]); err != nil {
			return agentworkspace.Made{}, err
		}
		rcs[i].Pin, rcs[i].PinFrom = true, rcs[i].From != ""
		clone, pinFrom := works[i].clone, rcs[i].PinFrom
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for k := range mf.Repos {
				if mf.Repos[k].Clone == clone {
					mf.Repos[k].Pin, mf.Repos[k].PinFrom = true, pinFrom
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// Step 6: the overlays and the mounts. The Location's overlay comes first,
	// when the Location is not itself a repository; then each clonable
	// repository's ignored directories and small files, in walk order.
	var first, binds []container.Mount
	overlayNo := 0 // overlays made, numbering their volumes and directories
	ignored := 0
	copied := int64(0)
	hasOutside := !slices.ContainsFunc(tree.Repos, func(r agentworkspace.Repo) bool { return r.Path == "." })
	if hasOutside {
		o, oerr := MakeOverlay(ctx, m.o.Docker, lockDir, id, name, location, st.overlays, overlayNo)
		if oerr != nil {
			return agentworkspace.Made{}, oerr
		}
		overlayNo++
		first = []container.Mount{{Source: o.Volume, Target: location, Volume: true}}
		if err = recordVolume(dir, o.Volume, location); err != nil {
			return agentworkspace.Made{}, err
		}
		if err = UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = o.Upper }); err != nil {
			return agentworkspace.Made{}, err
		}
	}
	for i, r := range tree.Repos {
		if r.Unclonable != "" {
			continue
		}
		w := works[i]
		out, holds := m.secretEntries(w.entries, func(rel string) bool { return repoPaths[filepath.Join(w.abs, rel)] })
		for j, e := range w.entries {
			rel := strings.TrimSuffix(e, "/")
			src := filepath.Join(w.abs, rel)
			if noted, left := out[rel]; left {
				if noted {
					notes = append(notes, fmt.Sprintf("%s is not in the place: it looks like a secret", relTo(location, src)))
				}
				continue
			}
			fi := w.infos[j]
			switch {
			case strings.HasSuffix(e, "/") && fi.IsDir():
				// A repository is mounted at its own path, not overlaid. One
				// deeper inside is a clone mounted over this overlay.
				if repoPaths[src] || holds[rel] {
					continue
				}
				if ignored == maxOverlays {
					notes = append(notes, fmt.Sprintf("%s is not in the place: a place has at most %d overlays", relTo(location, src), maxOverlays))
					continue
				}
				blocker, merr := makeRealDirs(w.clone, rel)
				if merr != nil {
					return agentworkspace.Made{}, merr
				}
				if blocker != "" {
					notes = append(notes, blockedNote(location, src, filepath.Join(w.abs, blocker), "overlaid"))
					continue
				}
				o, oerr := MakeOverlay(ctx, m.o.Docker, lockDir, id, name, src, st.overlays, overlayNo)
				if oerr != nil {
					return agentworkspace.Made{}, oerr
				}
				overlayNo++
				ignored++
				// The mount point is excluded in the clone, as the copies are.
				if err = excludeInClone(w.clone, rel); err != nil {
					return agentworkspace.Made{}, err
				}
				binds = append(binds, container.Mount{Source: o.Volume, Target: src, Volume: true})
				if err = recordVolume(dir, o.Volume, src); err != nil {
					return agentworkspace.Made{}, err
				}
			case fi.Mode().IsRegular():
				size := fi.Size()
				if size > maxCopyFile || copied+size > maxCopyTotal {
					notes = append(notes, fmt.Sprintf("%s is not copied: a file is copied up to 1 MiB, and 64 MiB in all", relTo(location, src)))
					continue
				}
				if err = realDirsAt(w.abs, filepath.Dir(rel), false); err != nil {
					return agentworkspace.Made{}, err
				}
				blocker, merr := makeRealDirs(w.clone, filepath.Dir(rel))
				if merr != nil {
					return agentworkspace.Made{}, merr
				}
				if blocker != "" {
					notes = append(notes, blockedNote(location, src, filepath.Join(w.abs, blocker), "copied"))
					continue
				}
				if err = copyFile(src, filepath.Join(w.clone, rel), fi.Mode().Perm()); err != nil {
					// The start holds the path already, tracked: the person's copy
					// is left out, and the start's is kept.
					if errors.Is(err, fs.ErrExist) {
						notes = append(notes, fmt.Sprintf("%s: tracked on the resume branch, not copied", relTo(location, src)))
						continue
					}
					return agentworkspace.Made{}, err
				}
				// The copy is excluded in the clone, so the place's add -A never
				// commits it, whatever ignore rules the start carries.
				if err = excludeInClone(w.clone, rel); err != nil {
					return agentworkspace.Made{}, err
				}
				copied += size
			default:
				notes = append(notes, fmt.Sprintf("%s is not copied: it is a link or another kind of file", relTo(location, src)))
			}
		}
	}
	// The ignore rules of each clone, as they stand now that every mount point and
	// copied file is excluded: what the tree's name is made with. Recorded host
	// side before the place starts, since the place may edit its own file.
	for i, r := range tree.Repos {
		if r.Unclonable != "" || left[i] {
			continue
		}
		over, rerr := recordExcludes(dir, works[i].clone)
		if rerr != nil {
			err = rerr
			return agentworkspace.Made{}, err
		}
		if over {
			notes = append(notes, noNameNote(relTo(location, works[i].abs)))
		}
	}

	// Each clone is mounted at its repository's host path; a repository that
	// cannot be cloned is bound read-only from the host.
	for i, r := range tree.Repos {
		abs := filepath.Join(location, r.Path)
		if left[i] {
			continue
		}
		if r.Unclonable != "" {
			binds = append(binds, container.Mount{Source: abs, Target: abs, ReadOnly: true})
			notes = append(notes, fmt.Sprintf("%s: %s; read-only from your machine, its .git included", relTo(location, abs), r.Unclonable))
			continue
		}
		binds = append(binds, container.Mount{Source: works[i].clone, Target: abs})
	}
	// The mounts in order: the outside overlay, then each clone, read-only
	// repository and overlay sorted by depth then path, so a parent is mounted
	// before what lies inside it; then each object directory read-only.
	var recs []Mount
	for _, b := range binds {
		if !b.Volume {
			recs = append(recs, Mount{Source: b.Source, Target: b.Target, ReadOnly: b.ReadOnly, Kind: "bind"})
		}
	}
	slices.SortStableFunc(binds, mountsByDepth)
	mounts := append(first, binds...)
	for i, d := range slots.Dirs() {
		target := ObjectsMount + "/" + strconv.Itoa(i)
		mounts = append(mounts, container.Mount{Source: d, Target: target, ReadOnly: true})
		recs = append(recs, Mount{Source: d, Target: target, ReadOnly: true, Kind: "objects"})
	}
	var unclonable []string
	for _, r := range tree.Repos {
		if r.Unclonable != "" {
			unclonable = append(unclonable, filepath.Join(location, r.Path))
		}
	}
	// The caches are resolved and checked against the mounts, then made: each one's
	// volume or directory, and the mounts it takes, which join the place's mounts
	// here but never mf.Mounts. Their variables are checked before the manifest and
	// the container, so a conflict fails the Make before any container exists.
	var caches []ManifestCache
	caches, err = m.placeCaches(ctx, req.Ecosystems, cachePlan{location: location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return agentworkspace.Made{}, err
	}
	st.caches = caches
	cm, err := m.makeCaches(ctx, cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: id, name: name, dir: dir, overlays: st.overlays, next: &overlayNo, mounts: mounts}, caches)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	mounts = append(mounts, cm.mounts...)
	notes = append(notes, cm.notes...)
	cacheVars, err := m.cacheEnv(req.Ecosystems, caches, m.o.Env)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if err = UpdateManifest(dir, func(mf *Manifest) {
		mf.Mounts = append(mf.Mounts, recs...)
		mf.Ignored = tree.Ignored
		mf.Unclonable = unclonable
		mf.Caches = caches
	}); err != nil {
		return agentworkspace.Made{}, err
	}
	// The walk's limits: what the place sees only through the outside overlay.
	if hasOutside {
		var parts []string
		if tree.DeepDirs > 0 {
			parts = append(parts, fmt.Sprintf("%d directories past depth %d", tree.DeepDirs, maxDepth))
		}
		if tree.Bare > 0 {
			parts = append(parts, fmt.Sprintf("%d bare repositories", tree.Bare))
		}
		if tree.Unreadable > 0 {
			parts = append(parts, fmt.Sprintf("%d unreadable directories", tree.Unreadable))
		}
		if len(parts) > 0 {
			notes = append(notes, andList(parts)+" are seen through the outside overlay only")
		}
	}

	// The services start first: the place's container joins their network.
	placeServices, err := m.startServices(ctx, st, svcPlan, req.Runtime)
	if err != nil {
		return agentworkspace.Made{}, err
	}

	// Steps 7 to 9: the container, its checks and the pid of its sleep.
	c, desc, err := m.startPlace(ctx, st, startSpec{
		image: req.Image, imageID: imageID, runtime: req.Runtime, limits: req.Limits, labels: req.Labels,
		location: location, workdir: req.Workdir, env: slices.Concat(m.o.Env, cacheVars),
		mounts: mounts, tmpfs: append(containerTmpfs(tmpfs), cm.tmpfs...), netw: netw,
		services: svcPlan.names(), group: group,
	})
	if err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 10: the place is made. What Make returns is recorded with it, so a
	// persistent place found later is this same Made.
	repos := make([]agentworkspace.Repo, 0, len(tree.Repos))
	for i, r := range tree.Repos {
		if r.Unclonable == "" {
			r.Head = rcs[i].StartHead
			r.Branch = strings.TrimPrefix(rcs[i].StartBranch, "refs/heads/")
		}
		repos = append(repos, r)
	}
	statement := agentworkspace.Made{
		ID:         id,
		Workdir:    req.Workdir,
		Descriptor: desc,
		Place:      placeFiles(c.Config().Place(), mounts),
		Repos:      repos,
		DeepDirs:   tree.DeepDirs,
		FetchHosts: hosts,
		Notes:      notes,
		Persistent: req.Persistent,
	}
	statement.Place.Services = placeServices
	if err = UpdateManifest(dir, func(mf *Manifest) { mf.Made, mf.Recorded = true, &statement }); err != nil {
		return agentworkspace.Made{}, err
	}
	m.keep(id, &livePlace{c: c, lock: lock})
	kept = true
	return statement, nil
}

// startSpec is what startPlace makes a place's container from.
type startSpec struct {
	image    string // what the container runs: the request's image, or an image id
	imageID  string // the content id the image had when the place's manifest recorded it
	runtime  agentworkspace.Runtime
	limits   agentworkspace.MakeLimits
	labels   map[string]string // the request's; the place's own label is added
	location string
	workdir  string   // relative to location
	env      []string // the maker's environment and the caches' variables
	mounts   []container.Mount
	tmpfs    []container.Tmpfs
	netw     container.Network
	services []string // the names of the place's services, whose network it joins
	group    *container.Group
}

// startPlace makes and starts the container of the place st describes, checks
// that the image has git, sh and rm, records the container and the pid of its
// keep-alive sleep in the manifest, and returns the container and its
// descriptor. st.container is set as soon as the container exists, so a failure
// unmakes it. Make and Derive share it.
func (m *DockerMaker) startPlace(ctx context.Context, st *makeState, s startSpec) (*container.Container, agentworkspace.Descriptor, error) {
	labels := map[string]string{}
	maps.Copy(labels, s.labels)
	labels[checkoutLabel] = st.id
	mounts := s.mounts
	if m.o.Offering != "" {
		mounts = append(slices.Clone(mounts), container.Mount{Source: m.o.Offering, Target: offeringPath, ReadOnly: true})
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, agentworkspace.Descriptor{}, err
	}
	crt, crtName := containerRuntime(s.runtime)
	c, err := container.New(ctx, container.Config{
		Image:          s.image,
		Runtime:        crt,
		RuntimeName:    crtName,
		Name:           st.name,
		User:           m.o.User,
		WorkDir:        filepath.Join(s.location, s.workdir),
		Env:            placeEnv(s.env),
		Mounts:         mounts,
		Tmpfs:          s.tmpfs,
		Network:        s.netw,
		Proxy:          m.placeProxy(s.netw),
		ServiceNetwork: len(s.services) > 0, ServiceNames: s.services, Group: s.group,
		Limits: container.Limits{
			CPUs:        s.limits.CPUs,
			MemoryBytes: s.limits.MemoryBytes,
			PIDs:        int64(s.limits.PIDs),
		},
		Labels: labels,
	}, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil {
		return nil, agentworkspace.Descriptor{}, err
	}
	st.container = c
	madeContainer(c)
	desc := c.Descriptor()
	if desc.Ref != s.imageID {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: the image %s changed while the place was made: its id was %s and the container runs %s", s.image, s.imageID, desc.Ref)
	}
	if err := UpdateManifest(st.dir, func(mf *Manifest) { mf.ContainerID, mf.Workdir = c.ID(), s.workdir }); err != nil {
		return nil, agentworkspace.Descriptor{}, err
	}

	// The image needs sh, git and rm.
	_, _, exit, xerr := c.Exec(ctx, []string{"/bin/sh", "-c", placePath + "command -v git && command -v sh && command -v rm"}, nil, "", nil)
	if xerr != nil {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: check the image: %w", xerr)
	}
	if exit != 0 {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: the image %s lacks git or sh, or rm, which a place needs", s.image)
	}

	// The real sleep's pid, recorded before anything else runs in the place.
	out, _, exit, xerr := c.Exec(ctx, []string{"/bin/sh", "-c", sleepScript}, nil, "", nil)
	if xerr != nil {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: find the place's sleep: %w", xerr)
	}
	pids := strings.Fields(string(out))
	if exit != 0 || len(pids) != 1 {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: the place has %d sleep processes under PID 1, want one (exit %d)", len(pids), exit)
	}
	pid, perr := strconv.Atoi(pids[0])
	if perr != nil {
		return nil, agentworkspace.Descriptor{}, fmt.Errorf("checkout: the place's sleep pid %q: %w", pids[0], perr)
	}
	if err := UpdateManifest(st.dir, func(mf *Manifest) { mf.SleepPID = pid }); err != nil {
		return nil, agentworkspace.Descriptor{}, err
	}
	return c, desc, nil
}

// placeDir is the state directory of the place id, under the resolved state
// directory, as Make makes it.
func (m *DockerMaker) placeDir(id string) (string, error) {
	stateDir, err := resolvedDir(m.o.StateDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(stateDir, id), nil
}

// keep records lp as the live place id, for the calls that end or use it.
func (m *DockerMaker) keep(id string, lp *livePlace) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live == nil {
		m.live = map[string]*livePlace{}
	}
	m.live[id] = lp
}

// placeTurn is a place's turn. Its slot is held by the one call that runs on the
// place; users counts the calls that hold or wait for the slot, and the entry
// goes when the last one leaves. users is guarded by DockerMaker.mu.
type placeTurn struct {
	slot  chan struct{}
	users int
}

// takeTurn waits until no other call runs on the place id, and then takes its
// turn. It returns the func that gives the turn back. An error is returned, and
// no turn held, when ctx ends first. A call takes its turn before it reads the
// place or its manifest, so two calls on one place never share its container or
// overwrite each other's manifest updates.
func (m *DockerMaker) takeTurn(ctx context.Context, id string) (func(), error) {
	m.mu.Lock()
	if m.turns == nil {
		m.turns = map[string]*placeTurn{}
	}
	t := m.turns[id]
	if t == nil {
		t = &placeTurn{slot: make(chan struct{}, 1)}
		m.turns[id] = t
	}
	t.users++
	m.mu.Unlock()
	leave := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		t.users--
		if t.users == 0 {
			delete(m.turns, id)
		}
	}
	select {
	case t.slot <- struct{}{}:
		return func() {
			<-t.slot
			leave()
		}, nil
	case <-ctx.Done():
		leave()
		return nil, fmt.Errorf("checkout: place %s: waiting for another call on it: %w", id, ctx.Err())
	}
}

// place returns the place id this maker holds, and its manifest. A place it
// does not hold is taken over: its state directory is locked (ErrLocked passes
// through), its manifest read, and its container attached, which takes the
// container's lock. The place is then held until its end. A container that is
// not running is an error that names Sweep, which recovers such a place; the
// state directory's lock is released then. An id that is not
// placeIDPattern's form is refused before any path is made from it.
func (m *DockerMaker) place(ctx context.Context, id string) (*livePlace, Manifest, error) {
	return m.placeHeld(ctx, id, false)
}

// placeHeld is place. With abandon set, an rw place whose container is stopped or
// gone is held with no container even when its work is not packed: Abandon ends
// such a place without recovering anything (rwAbandonUnpacked), and its pack
// reports the place unpacked. Every other caller keeps place's refusal.
func (m *DockerMaker) placeHeld(ctx context.Context, id string, abandon bool) (*livePlace, Manifest, error) {
	if !placeIDPattern.MatchString(id) {
		return nil, Manifest{}, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return nil, Manifest{}, err
	}
	m.mu.Lock()
	lp := m.live[id]
	m.mu.Unlock()
	if lp != nil {
		mf, err := ReadManifest(dir)
		return lp, mf, m.goneError(id, err)
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, Manifest{}, err
	}
	lock, err := LockDir(dir)
	if err != nil {
		return nil, Manifest{}, m.goneError(id, err)
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return nil, Manifest{}, errors.Join(m.goneError(id, err), lock.Unlock())
	}
	c, err := container.Attach(ctx, mf.ContainerID, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil && errors.Is(err, container.ErrNotRunning) && mf.Mode == rwModeName && (abandon || packed(&mf)) {
		// An rw place whose container is stopped or gone, and whose work is all in
		// saved bundles, has nothing left to stop: it is held with no container, and
		// its return finishes it (rwreturn.go). An abandon holds one whose work is not
		// packed too (rwAbandonUnpacked ends it).
		lp = &livePlace{lock: lock}
		m.keep(id, lp)
		return lp, mf, nil
	}
	if err != nil {
		uerr := lock.Unlock()
		if errors.Is(err, container.ErrNotRunning) && mf.Mode == rwModeName {
			err = rwNotRecovered(dir, err)
		} else if errors.Is(err, container.ErrNotRunning) {
			err = fmt.Errorf("checkout: place %s has no running container, and Sweep recovers such a place: %w", id, err)
		}
		return nil, mf, errors.Join(err, uerr)
	}
	lp = &livePlace{c: c, lock: lock}
	m.keep(id, lp)
	return lp, mf, nil
}

// makeState is what a Make has made so far, so that a failure unmakes exactly
// that.
type makeState struct {
	id, name, image string
	dir, overlays   string
	container       *container.Container
	// caches are the place's caches as Make recorded them, removed by unmake.
	caches []ManifestCache
	cloned []string // the path of each repository cloned, whose pins are unpinned
	// services is the place's services once they are started, ended by unmake.
	services *container.ServiceEnv
}

// unmake removes what a failed Make made: the container, the overlay volumes
// and their directories, the pins in each cloned repository, and the place's
// directory with its clones. The directory goes only when all of that is gone;
// otherwise it stays with its manifest, for a recovery to finish. Each step's
// error is collected.
func (m *DockerMaker) unmake(ctx context.Context, st *makeState) error {
	var errs []error
	if st.container != nil {
		if err := st.container.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("checkout: end the container: %w", err))
		}
	}
	if err := m.closeServices(ctx, st); err != nil {
		errs = append(errs, fmt.Errorf("checkout: end the services: %w", err))
	}
	// The caches go with the container, before the overlays (removeCaches).
	if err := removeCaches(ctx, m.o.Docker, st.dir, &Manifest{ContainerName: st.name, ImageID: st.image, Caches: st.caches}); err != nil {
		errs = append(errs, err)
	}
	if err := RemoveOverlays(ctx, m.o.Docker, st.id, st.name, st.image, st.overlays); err != nil {
		errs = append(errs, err)
	}
	for _, repo := range st.cloned {
		if err := Unpin(ctx, m.o.Git, repo, st.id); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if err := os.RemoveAll(st.dir); err != nil {
		return fmt.Errorf("checkout: remove the place's directory: %w", err)
	}
	return nil
}

// repoWork is what one clonable repository leaves for the steps after its
// clone: the clone, and its ignored entries with their Lstat.
type repoWork struct {
	abs     string        // the repository's path on the host
	clone   string        // the clone's directory
	entries []string      // its ignored entries in path order; a directory ends in "/"
	infos   []fs.FileInfo // each entry's Lstat, parallel to entries
}

// secretEntries is what LooksSecret leaves out of entries, a repository's
// ignored entries in path order: true for one with a note of its own, false for
// what is listed in a directory left out; and the directories that hold one.
// repo says which entries are repositories, which are not asked about.
func (m *DockerMaker) secretEntries(entries []string, repo func(rel string) bool) (out, holds map[string]bool) {
	if m.o.LooksSecret == nil {
		return nil, nil
	}
	out, holds = map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		rel := strings.TrimSuffix(e, "/")
		if repo(rel) {
			continue
		}
		if _, under := out[path.Dir(rel)]; under {
			out[rel] = false
		} else if m.o.LooksSecret(rel) {
			out[rel] = true
			for d := path.Dir(rel); d != "."; d = path.Dir(d) {
				holds[d] = true
			}
		}
	}
	return out, holds
}

// refreshStartTrees recomputes the start tree of each clone that holds nested
// clones, with TreeOfWith and each nested clone's start head at its path, and
// stores it in rcs and in the manifest. The gitlink a place shows at a nested
// clone is that clone's HEAD, which may be ahead of the commit the superproject
// records. Only a path the clone's index holds as a gitlink is passed: add -A
// leaves an ignored nested repository out, and so must the tree. A nested
// clone inside another clonable repository is found by its own superproject,
// the nearest one, since the outer index holds no gitlink for it.
func (m *DockerMaker) refreshStartTrees(ctx context.Context, dir, location string, repos []agentworkspace.Repo, works []repoWork, rcs []ManifestRepo) error {
	for i, r := range repos {
		if r.Unclonable != "" {
			continue
		}
		abs := filepath.Join(location, r.Path)
		links := map[string]string{}
		for j, o := range repos {
			inner := filepath.Join(location, o.Path)
			if o.Unclonable != "" || inner == abs || !contains(abs, inner) {
				continue
			}
			rel, err := filepath.Rel(abs, inner)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			// A literal pathspec: a name with a glob character matches only itself.
			listed, err := m.o.Git.Run(ctx, works[i].clone, "ls-files", "-s", "--", ":(literal)"+rel)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(string(listed), "160000 ") {
				continue
			}
			links[rel] = rcs[j].StartHead
		}
		if len(links) == 0 {
			continue
		}
		// A resumed clone's tree is an agent's: none of the person's filter drivers
		// may run over it (Git.NoPersonConfig). The person's own tree keeps their
		// configuration, as in Clone.
		g := m.o.Git
		if rcs[i].From != "" {
			g = g.NoPersonConfig()
		}
		var tree string
		if err := WithHostObjects(works[i].clone, rcs[i].Objects, func() (err error) {
			tree, err = TreeOfWith(ctx, g, works[i].clone, links)
			return err
		}); err != nil {
			return err
		}
		rcs[i].StartTree = tree
		if err := UpdateManifest(dir, func(mf *Manifest) {
			for k := range mf.Repos {
				if mf.Repos[k].Clone == works[i].clone {
					mf.Repos[k].StartTree = tree
					mf.Repos[k].Gitlinks = links
				}
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// placeTmpfs are the writable memory mounts every place is given: /tmp and the
// home directory, each 1777 with its size. The manifest records them, so a
// recovery run can rebuild them.
func placeTmpfs() []Tmpfs {
	mode := os.ModeSticky | 0o777
	return []Tmpfs{
		{Target: "/tmp", Size: tmpSize, Mode: mode},
		{Target: placeHome, Size: homeSize, Mode: mode},
	}
}

// containerTmpfs is ts as the container's tmpfs mounts.
func containerTmpfs(ts []Tmpfs) []container.Tmpfs {
	out := make([]container.Tmpfs, 0, len(ts))
	for _, t := range ts {
		out = append(out, container.Tmpfs{Path: t.Target, SizeBytes: t.Size, Mode: t.Mode})
	}
	return out
}

// placeFiles is p with the access and role of its mounts that the container's
// statement does not know: each volume is an overlay, whose writes are not
// kept, and each object directory is read-only and a cache, a store the clones
// borrow. A clone stays read-write, a project. The container's statement gives
// every writable mount the project role, so the place's files say what the
// overlays are, not that they are the project's own writable clones.
func placeFiles(p agentworkspace.Place, mounts []container.Mount) agentworkspace.Place {
	if p.Files == nil {
		return p
	}
	volumes := map[string]bool{}
	for _, m := range mounts {
		if m.Volume {
			volumes[m.Target] = true
		}
	}
	for i, m := range p.Files.Mounts {
		switch {
		case volumes[m.Path]:
			p.Files.Mounts[i].Access = agentworkspace.AccessOverlay
		case strings.HasPrefix(m.Path, ObjectsMount+"/"):
			p.Files.Mounts[i].Access = agentworkspace.AccessRO
			p.Files.Mounts[i].Role = agentworkspace.RoleCache
		}
	}
	return p
}

// placeEnv is the environment a place runs with: env, with HOME set to the
// place's home directory unless env names HOME itself.
func placeEnv(env []string) []string {
	out := slices.Clone(env)
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); name == "HOME" {
			return out
		}
	}
	return append(out, "HOME="+placeHome)
}

// recordVolume records in dir's manifest the overlay volume, mounted at target.
func recordVolume(dir, volume, target string) error {
	return UpdateManifest(dir, func(mf *Manifest) {
		mf.Volumes = append(mf.Volumes, volume)
		mf.Mounts = append(mf.Mounts, Mount{Source: volume, Target: target, Kind: "volume"})
	})
}

// resolvedDir makes dir when it is missing, and returns it with its symbolic
// links resolved.
func resolvedDir(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("checkout: directory %s: %w", dir, err)
	}
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("checkout: directory %s: %w", dir, err)
	}
	return r, nil
}

// contains reports whether p is dir or lies under it. Both are clean absolute
// paths.
func contains(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// overlaps reports whether a is b, holds it or lies under it.
func overlaps(a, b string) bool {
	return contains(b, a) || contains(a, b)
}

// relTo is p relative to base, for the notes; p itself when it has no such
// path.
func relTo(base, p string) string {
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return p
	}
	return rel
}

// andList joins parts as an English list: "a", "a and b", "a, b and c".
func andList(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// appendLine appends line and a newline to the file at name, which is made
// when it does not exist.
func appendLine(name, line string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(line + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// realDirsAt is realDirs for the host directory dir: it opens dir as a root,
// so each directory of rel is checked, and made when create is set, without
// following a link.
func realDirsAt(dir, rel string, create bool) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return realDirs(root, rel, create)
}

// makeRealDirs makes each directory of rel under the host directory dir, as
// realDirsAt does, but never through a link: each part is looked at alone,
// under an os.Root, and a missing one is made. It returns the first part of
// rel that is a file or a link, which is in the way and is not followed, and
// makes nothing beneath it; "" when no part is in the way.
func makeRealDirs(dir, rel string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	cur := ""
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := root.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := root.Mkdir(cur, 0o755); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case !fi.IsDir():
			return cur, nil
		}
	}
	return "", nil
}

// blockedNote is the note for the path src, which is left out of the place
// (verb says how: "copied", "overlaid" or "in the place"), because the place's
// start holds a file or a link at at, in its way.
func blockedNote(location, src, at, verb string) string {
	return fmt.Sprintf("%s: %s is a file or link in the place's start, so it is not %s", relTo(location, src), relTo(location, at), verb)
}

// blockedWhy is the reason a repository is given as unclonable when the place's
// start holds a file or a link at at, in its way: the repository is then left
// out of the place.
func blockedWhy(location, at string) string {
	return fmt.Sprintf("%s is a file or link in the place's start, so the repository is not in the place", relTo(location, at))
}

// excludeInClone adds the path rel, relative to the top of the clone, to the
// clone's .git/info/exclude, so git leaves it out of the place's status and
// add -A. The file is made when it is missing.
func excludeInClone(clone, rel string) error {
	return appendLine(filepath.Join(clone, ".git", "info", "exclude"), excludePattern(filepath.ToSlash(rel)))
}

// excludePattern is the git exclude pattern that matches only the path rel,
// relative to the top of its repository: anchored with "/", and with the glob
// characters, a backslash and a space escaped, so the name is taken as it is.
func excludePattern(rel string) string {
	var b strings.Builder
	b.WriteByte('/')
	for _, r := range rel {
		if strings.ContainsRune(`[*?\ `, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// newPlaceID is a random place id: 12 lowercase hex digits.
func newPlaceID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("checkout: place id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// maxRecordedExcludes is the most text of a clone's exclude file the maker records.
// The recorded rules reach the place as one argument, which a container caps at 128 KiB
// (MAX_ARG_STRLEN); a repository with more has no tree name.
const maxRecordedExcludes = 64 << 10

// excludesRecord is the text to record for the exclude file's contents data: nil when it
// is over maxRecordedExcludes, else the text with any NUL removed (an argument cannot
// hold one).
func excludesRecord(data []byte) *string {
	if len(data) > maxRecordedExcludes {
		return nil
	}
	text := strings.ReplaceAll(string(data), "\x00", "")
	return &text
}

// noNameNote is the note for a repository whose exclude rules were too large to record.
func noNameNote(rel string) string {
	return fmt.Sprintf("%s has no tree name: its exclude rules are over the %d bytes the maker records", rel, maxRecordedExcludes)
}

// recordExcludes reads the clone's .git/info/exclude, as the maker has left it, and
// records its text in the place's manifest for the clone. The place has not started,
// so nothing else writes the file. It reports whether the text was over the bound, and
// so not recorded.
func recordExcludes(dir, clone string) (tooLarge bool, err error) {
	data, err := os.ReadFile(filepath.Join(clone, ".git", "info", "exclude"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	text := excludesRecord(data)
	return text == nil, UpdateManifest(dir, func(mf *Manifest) {
		for k := range mf.Repos {
			if mf.Repos[k].Clone == clone {
				mf.Repos[k].Excludes = text
			}
		}
	})
}
