# Derive: a place made from a running place

This note is the design of stage 2 of `docs/proposals/environments.md`:
three operations a maker may offer beside the `Maker` contract, and their
implementation in `checkout`. Read `docs/checkout.md` first; this note
names its parts and changes none of its rules.

Nothing here knows a language. A caller gives commands; `agentecosystem`
is the caller that will know which.

## What it adds

| Operation | What it does | Who calls it |
| --- | --- | --- |
| `Derive` | makes a second place from a snapshot of a running place | the harness, for a peer's place |
| `Run` | derives a place, runs a plan in it in two steps, and unmakes it | the harness, for a check |
| `Bring` | brings a returned place's branches into a running place | the harness, for a peer's work |

Each is an optional interface in the root package, as `Starter` is to
`Workspace`, so `Maker` does not change and a maker that offers none is
still a maker:

```go
type Deriver interface {
    Derive(ctx context.Context, from string, req DeriveRequest) (Made, error)
}
type PlanRunner interface {
    Run(ctx context.Context, from string, plan Plan) (RunResult, error)
}
type Bringer interface {
    Bring(ctx context.Context, into, from string) (Brought, error)
}
```

`from` and `into` are place ids. Every type serialises to JSON, as every
maker type does.

## Root types (`maker.go`, standard library only)

```go
type DeriveRequest struct {
    Workdir  string            // as MakeRequest.Workdir; "" keeps the source's
    Limits   MakeLimits        // zero fields keep the source's; never above them
    Network  *PlaceNetwork     // nil keeps the source's; never wider
    Labels   map[string]string
    Baseline *Baseline         // nil: per-place caches start empty
}

// Baseline names the cache a derived place's per-place caches lie over.
type Baseline struct {
    Build [][]string // commands that fill the caches, run at the pin
    Dir   string     // relative to the location
    Env   []string
}

type Plan struct {
    Baseline *Baseline
    Build    [][]string // step one: no project code is meant to run
    Run      [][]string // step two: project code runs
    Dir      string     // relative to the location
    Env      []string
    Restore  []string   // paths laid over the tree from the pin
    Remove   []string   // paths removed from the tree
    Timeout  time.Duration // of both steps together; zero is the maker's
    MaxOutput int64        // bytes of each step's output; zero is the maker's
}

type RunResult struct {
    Build, Run StepResult
    Restored   []string // paths laid over, as found at the pin
    Removed    []string // paths removed that were present
    Changed    []string // paths that differ from the pin, outside Restore
    Unsplit    bool     // the plan gave no Build, so nothing was split
    Notes      []string
}

type StepResult struct {
    Ran      bool
    Exit     []int  // one for each command that ran; a step stops at the first non-zero
    Output   string // host path of the step's output file, stdout and stderr in order
    Bytes    int64
    Overflow bool   // the output passed MaxOutput; the step was ended and failed
    TimedOut bool
}

type Brought struct {
    Repos []BroughtRepo // path, the refs written in the place, each one's oid
}
```

`Restore` and `Remove` are path patterns in the grammar `fetch` already
has for manifests (a literal, `**/name`, `dir/**`). A pattern that
leaves the location is refused. `Plan.Check` and `DeriveRequest.Check`
report every fault joined, as `MakeRequest.Check` does.

Errors: `ErrNotDerivable` (the source is not a clone-mode place that is
running), `ErrTooManyPlaces`, `ErrWider` (a request asks for more than
the source has), and the existing sentinel errors of a place that is
gone or busy.

## The snapshot

For each repository of the source place, in manifest order:

1. **In the place** (`livePlace.Exec`, the in-place git of `pack.go`):
   `GIT_INDEX_FILE=<tmp> git read-tree HEAD`, `git add -A` under that
   index, `git write-tree`, `git commit-tree <tree> -p HEAD` with the
   maker's identity and a fixed date, then `git bundle create - <start>..<commit>`
   streamed out through the existing `bundleSink`, so `MaxBundle` holds.
   `<start>` is the repository's start oid from the manifest. No ref is
   written in the place, and its index, branch and stash are untouched;
   the temporary index is removed. A repository with no commit since the
   start and a clean tree is taken at its start oid with no bundle.
2. **On the host:** the existing head listing and name checks
   (`listHeads`), then a quarantine as `lander.quarantine` makes one: a
   bare repository with an empty template whose alternates name the
   person's object directory alone. The bundle is not unbundled into it
   but fetched, with `fetch.fsckObjects` and `transfer.fsckObjects` on,
   so the objects that are new are checked as they arrive and nothing
   walks the person's history. `checkGitlinks` runs as it does for a
   return. The snapshot is held as `refs/derive/<n>`.
3. The quarantine lives at `StateDir/<derived id>/quarantine/<clone>` and
   is removed with the derived place. Nothing is written to the person's
   repository: no ref, no object.

The rule of `docs/checkout.md` holds as it stands: host git runs in the
person's repository (to read its object directory's path) and in a
directory only the host writes. It never runs in the source place's
clone, and the derived place never has the source place's objects as an
alternate.

A snapshot holds tracked changes and untracked files that are not
ignored. Ignored files are not in it. Files outside the repositories
(the outside overlay) are not carried.

## The derived place

`Derive` makes a place as `Make` does, with these differences:

- **Its clones** are cloned from the quarantines, with the person's
  object directories as their alternates, exactly as `Make`'s clones
  have them (`Clone`, then `WithHostObjects` at start). The work tree is
  the snapshot's tree; HEAD is a branch `derived/<id>` at the snapshot.
- **Its pin** is the source's: the start oids and start refs in its
  manifest are copied from the source's manifest, not taken from the
  snapshot. `Restore` reads from them.
- **Its mode** is clone. A source in rw mode is `ErrNotDerivable` in
  this stage.
- **Its image, runtime, user and ecosystems** are the source's. Limits
  and network are the source's or narrower (`ErrWider` otherwise): no
  limit above the source's, and a network whose hosts are a subset.
- **Shared caches** are mounted as `Make` mounts them: an overlay with a
  fresh upper layer over the host's directory, or a read-only bind. The
  source place's upper layer is not read.
- **Per-place caches** are an overlay with a fresh upper layer over the
  baseline's directory for that cache (below), or an empty directory
  when there is no baseline.
- **Its manifest** records `derived_from: <source id>`, and the source's
  manifest lists its derived places.
- **Its return** (`Return`, `Abandon`) packs and checks as any place's
  does, but lands in the maker's state, not in the person's repository:
  the checked bundle is kept at `StateDir/<id>/returned/<clone>.bundle`
  with its heads, for `Bring`. `Returned` says so. A derived place is
  never persistent.
- **Its life** ends with `Return` or `Abandon`, and `Sweep` unmakes one
  whose source is gone. Returning or abandoning the source ends its
  derived places first, abandoning those not returned and saying which.

The source place keeps running throughout. `Derive` takes the source's
turn (`takeTurn`) only for the snapshot, so a `Fetch` or a second
`Derive` waits for that and no longer.

## The baseline cache

A place can write its own per-place caches, so a derived place must not
start from them. It starts from a baseline: caches filled by commands
the caller names, run by the maker at the pin, in a place nothing else
writes.

- **Key.** The hash of: each repository's start oid, the image digest,
  the runtime, the ecosystems, and the baseline's commands, directory
  and environment. It is held at `StateDir/baselines/<key>/`, with one
  directory for each per-place cache and a `done` file.
- **Built once.** The first `Derive` or `Run` that names a baseline with
  no `done` file builds it, under a lock on the key, so a second caller
  waits and then finds it. The maker makes a place from the pin itself
  (clones at the start oids, no snapshot, no network), mounts the
  baseline's cache directories read-write as its per-place caches, runs
  the commands, and unmakes the place. A command that exits non-zero
  does not fail the baseline: what was built is kept, and the exit
  statuses are recorded beside `done` and repeated in the result's
  notes. (A pin whose tests do not all compile is the ordinary case.)
- **Never written again.** After `done`, the directories are only ever
  the lower layer of overlays. That is what makes them safe to share
  (no place writes them) and safe to mount (an overlay's lower layer
  must not change under it).
- **Removed** by `Sweep` when no place's manifest names the key and it
  is older than a day.

What runs in a baseline build is the person's code at the pin, in a
place of its own. Nothing an agent wrote is in it.

## Running a plan

`Run(from, plan)`:

1. Checks the plan, counts against the cap, snapshots `from` and derives
   a place with the plan's baseline and no network, whatever the
   source's network is.
2. **Lays the tree out**, on the host, in the derived clone before the
   container starts (the one moment host file writes into a clone are
   allowed, as `Make`'s own): removes every path matching `Remove`, then
   for every path matching `Restore` at the pin writes the pin's content
   over it (read with `git cat-file` from the person's repository). A
   path whose parent in the tree is a symbolic link has that link
   replaced by a directory first. Writes go through an `os.Root` on the
   clone. `Changed` is every path that differs from the pin and matched
   no `Restore` pattern, from `git diff --name-only` in the quarantine.
3. **Build step:** runs `plan.Build` in order in the container, in
   `plan.Dir`, with the place's cache environment and `plan.Env`. Output
   goes to `StateDir/<id>/runs/build.out`.
4. **Run step:** runs `plan.Run` in the same container with every
   per-place cache's variable pointed at a fresh empty directory under
   the place's temporary directory. Output goes to `runs/run.out`.
   Nothing reads the build step's overlay after this point: it is
   removed with the place.
5. Unmakes the place, keeping the output files, which are moved to
   `StateDir/<from>/runs/<n>/` and live as long as the source place.

A step stops at its first command that exits non-zero; the run step
runs even when the build step failed, since a build that fails for one
package is the ordinary case and the commands themselves decide what to
do with what was built. A step whose output passes `MaxOutput`, or the
plan's `Timeout`, is ended by the ladder the container already has and
marked. With no `Build`, the run step is the whole plan and `Unsplit` is
set.

`Run` returns exit statuses and paths. It parses nothing: reading the
output is the caller's.

What the split is for: project code must not be able to write a cache
that a later build reads. Within one `Run`, the build step finishes
before any project code runs, and each `Run` has an overlay of its own.
It does not stop one command of the run step from leaving something for
a later command of the same step; a caller that needs that gives one
command, or runs twice.

## Bringing work in

`Bring(into, from)` gives a running place the work a derived place
returned:

1. `from` must be a returned derived place whose bundles are held, and
   `into` a running place that holds the same repositories (by path).
2. For each repository, the host copies the checked bundle into the
   `into` place's clone at `.git/workspace-in/<from>.bundle`, through an
   `os.Root` on the clone, as `Fetch` writes files in.
3. In the place, `git fetch <bundle> 'refs/heads/*:refs/remotes/derived/<from>/*'`
   runs with the in-place git, and the bundle file is removed.
4. `Brought` lists the refs written. Merging them is the agent's, with
   git in its place.

The bundle was checked on the host when `from` returned, so what enters
is a file the host made from objects it checked. Host git does not run
in the `into` clone.

## The cap

`DockerOptions.MaxPlaces` bounds the places a maker holds at once:
made, derived, and the places `Run` and a baseline build make. Zero is
the default of 8. `Make`, `Derive` and `Run` past it return
`ErrTooManyPlaces`, counted under the state lock from the manifests of
places whose containers run. A baseline build counts as one.

## Where the code goes

| File | Holds |
| --- | --- |
| `maker.go` | the three interfaces, the types, their `Check`s, the errors |
| `checkout/snapshot.go` | the in-place snapshot and its bundle |
| `checkout/quarantine.go` | a quarantine that is kept, fetched into with object checks; `lander.quarantine` stays for landing |
| `checkout/derive.go` | `DockerMaker.Derive`, the derived manifest, narrowing checks |
| `checkout/baseline.go` | the key, the lock, the build, the sweep |
| `checkout/plan.go` | `DockerMaker.Run`, the tree layout, the two steps, output files |
| `checkout/bring.go` | `DockerMaker.Bring`, and a derived place's return into state |
| `checkout/docker.go`, `place.go`, `manifest.go` | the cap, `derived_from`, sweep and end-of-source rules |
| `docs/checkout.md` | a section pointing here, and the manifest's new members |

## Tests

As `Make` and `Return` are tested: with the fake `Docker` and real git
under `t.TempDir()` for every step that needs no container, and with
`//go:build docker` tests for the whole path.

Without docker:
- a snapshot holds a committed change, an uncommitted change and an
  untracked file, and leaves the source's index, branch and status as
  they were;
- the quarantine's alternates name the person's objects alone, and a
  bundle holding a corrupt object, a gitlink added at a new path, or a
  ref name outside the charset is refused;
- a loose object planted in the source clone under the id of a pinned
  blob does not reach the derived tree;
- `Restore` writes the pin's content over a changed file, through a
  symbolic-link parent replaced by a directory, and refuses a pattern
  that leaves the location; `Remove` removes; `Changed` lists the rest;
- narrowing: a wider network or a higher limit is `ErrWider`;
- the baseline key changes with each of its inputs; two callers build
  it once; a non-zero command leaves a usable baseline and a note;
- the cap refuses the ninth place and counts a place again once one is
  unmade;
- a returned derived place writes nothing to the person's repository,
  and `Bring` writes only under `refs/remotes/derived/<from>/`.

With docker:
- `Run` over a Go module: a change in the source place is in the run,
  a file restored from the pin is the pin's, a cache entry planted in
  the source place's build cache is not used, and a cache entry written
  by the run step is gone from the next `Run`;
- a step that passes `MaxOutput`, and one that passes `Timeout`, ends
  and is marked;
- the source place is unchanged and still running afterwards;
- `Derive`, work in the derived place, `Return`, `Bring`, and a merge
  in the source place;
- returning the source abandons a derived place not returned.

## What was measured

On the layout above, by hand, before any of it was written (docker, 4
CPUs, no network, a Go module of three packages): snapshot 0.03 s;
bundle, quarantine and checked fetch 0.1 s; clone 0.06 s; baseline
20 s, once; build step 3.0 s; run step 1.0 s; one `Run` end to end
about 4.8 s. The docker tests here are to show the same shape, not the
numbers.

## Not in this stage

- A source in rw mode.
- Carrying ignored files into a derived place.
- Services beside a derived place (stage 5).
- What a plan's commands are and what their output means (stage 3,
  `agentecosystem`).
- Serving these operations from workspace-mcp, which follows this
  release.
