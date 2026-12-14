# Checkout: turning a place on the computer into a workspace

This note is the design of the root `Maker` contract and of the `checkout`
package, which implements it over `container`. Like `container`, `checkout`
uses the standard library alone (it runs the git and docker command lines), so
it is a package of the root module, released with it, not a nested module. It was settled in two review
rounds. The workspace offering plan (dax `docs/plans/proposals/workspace-offering.md`,
sections on checkout and the Maker) is its source.

## What it does

A person points at a location: one repository, or a folder holding several
(such as a workspace of sibling repositories). `Make` builds a place that
holds clones of the repositories and an overlay of everything else, runs it in
a container with no network, and returns what the place is. The agent works
inside it, and may commit as often as it likes. `Return` carries the work back
as git objects only: each repository is packed into a bundle inside the
container, and the host checks the bundle's objects before any of them reach
the person's repository, where the work lands on a new branch
`workspace/<id>/<branch>`. Nothing else leaves the place. Files changed outside
the repositories are listed as discards and dropped.

The model is offered only `Fetch` (as `box_fetch`). `Make`, `Return`,
`Discards`, `Status`, `Abandon` and `Sweep` are the harness's.

## Root types (package `agentworkspace`, `maker.go`, standard library only)

Every type crosses MCP, so every field serialises to JSON: errors are strings
or codes, never `error`.

```go
type MakeMode string
const ModeClone MakeMode = "clone" // the default; ModeRW is reserved
const ModeRW MakeMode = "rw"
var ErrModeUnsupported = errors.New("agentworkspace: mode not supported")

type MakeRequest struct {
    Location   string            // absolute host path
    Mode       MakeMode          // "" means ModeClone; ModeRW is refused for now
    Image      string
    Runtime    string            // "", "runsc", "kata", ...
    Limits     Limits            // CPUs, MemoryBytes, Pids
    Ecosystems []string          // names from the maker's config
    Labels     map[string]string
    From       []ResumeFrom      // resume earlier work
}
type ResumeFrom struct{ Path, Branch string } // Path relative to Location

type Made struct {
    ID         string
    Descriptor Descriptor
    Place      Place
    Repos      []Repo
    DeepDirs   int                  // directories past the walk depth, counted, not walked
    FetchHosts map[string][]string  // ecosystem -> hosts, from the maker's config only
}
type Repo struct {
    Path       string // relative to Location; "" or "." for the Location itself
    Head       string // start oid
    Branch     string // start branch, "" when detached
    Remote     string
    Unclonable string // reason, when the repo could not be cloned (ignored ones only reach here)
    ReadOnly   bool   // an ignored unclonable repo, bound read-only
}

type FetchRequest / FetchResult // mirror fetch.Job / fetch.Result without importing fetch

type Returned struct {
    Repos         []ReturnedRepo
    Discards      DiscardList
    LostWorktrees []string
    Review        []ReviewItem
    Notes         []string
}
type ReturnedRepo struct {
    Path, Branch, Head string
    Commits            int
    Err                string // "" when it landed
    Retryable          bool   // Err is worth another Return
    Bundle             string // host path of the kept bundle after a terminal Err
}
type DiscardList struct {
    Items []Discard // capped
    Total int
    Bytes int64
}
type Discard struct{ Path string; Size int64; Kind string } // Kind: file, dir, link, deleted
type ReviewItem struct{ Path, Reason string } // gitlink, bare-repo layout, hook manager config

type PlaceStatus struct{ ... } // per repo: head, dirty count, ahead count

type Swept struct{ ID, Action, Err string }

type Maker interface {
    Make(ctx context.Context, req MakeRequest) (Made, error)
    Fetch(ctx context.Context, id string, req FetchRequest) (FetchResult, error)
    Return(ctx context.Context, id string) (Returned, error) // partial result beside an error; retryable
    Discards(ctx context.Context, id string) (DiscardList, error)
    Status(ctx context.Context, id string) (PlaceStatus, error)
    Abandon(ctx context.Context, id string) (Returned, error) // keeps bundles already saved, removes the place
    Sweep(ctx context.Context) ([]Swept, error)
}
```

Network, user, env and the read-only offering binary are options of the docker
maker's constructor, not request fields, so a request stays serialisable and a
caller cannot widen them.

## The walk (port of dax #283 `internal/box/tree.go`)

- Depth 8, no symlink followed. Directories past depth 8 are counted in
  `DeepDirs`; the repos in them are not seen.
- A repository is unclonable when it is shallow, a partial clone, SHA-256, or
  otherwise refused by the clone. An unclonable repository that is not ignored
  by its parent refuses `Make` with the reason. An ignored one is bound
  read-only (#283 `prepare.go:198-202`).
- Ignored directories (build output, `.worktrees/`, `node_modules`) get their
  own overlays; worktrees found in them are recorded so `Return` can find them.

## The place

- Each clonable repository is cloned on the host before the place starts
  (#283 `clone.go`), carrying the person's dirty and untracked files, and
  pinned in the person's repository (`refs/workspace-pin/<id>/...`) until its
  return lands.
- When the Location is not itself one repository, the place gets an overlay of
  the Location (#283 `prepare.go:215-224`) with the clones mounted over it.
  `Discards` lists that overlay's upper directory only.
- The docker backend creates and removes its own overlay volumes (port of #283
  `overlay.go`). Every lower directory and the Location pass
  `container.CheckSource(path, lockDir)`. `Make` refuses a Location that
  equals, holds or lies under the state directory or the lock directory, and
  refuses a remote docker endpoint before any volume is made.
- The image needs `sh` and `git`; `Make` checks them. The real `sleep`'s PID is
  recorded at `Make`, before anything else runs in the place.

## Host git

Host git never runs in a clone after the place has started. Before start,
`Make` runs it only in clones it made itself and in the person's repositories.

Every host git call strips every inherited `GIT_*` variable, keeps the person's
`HOME`, `XDG_CONFIG_HOME`, global and system config (excludes, lfs filters,
identity and `safe.directory` come from there), and sets:
`GIT_TERMINAL_PROMPT=0`, `GIT_ASKPASS=/bin/false`, `GIT_PAGER=cat`, `LC_ALL=C`,
`GIT_OPTIONAL_LOCKS=0`, and `-c core.fsmonitor=false -c core.hooksPath=/dev/null
-c core.sshCommand= -c protocol.ext.allow=never`.

## Return

1. **Step A** (one `ExecStream` script, timed out, output capped): SIGSTOP
   every process except PID 1, the recorded sleep and itself, then SIGKILL,
   rescanning until clean (zombies ignored), at most 20 passes. Then, per
   repository, with `-c core.hooksPath=/dev/null -c core.fsmonitor=false
   -c commit.gpgsign=false`: if the tree differs from the start tree, leave new
   nested repositories out of the index, and commit what is left with the
   repository's identity or `agentworkspace`.
   If the kill cannot finish (pids limit full, 20 passes), the container is
   removed and the pack reruns under `container.Run` with no network over the
   same volumes; worktrees under `/tmp` are reported lost.
2. **Step B** (per repository whose refs moved, timed out): `git bundle create
   - --stdin` with the refs and `^<start oid>` lines, streamed into a temporary
   file in the state directory, renamed when complete. `MaxBundle` (default
   2 GiB) cancels the exec. A failed pack keeps the volumes.
3. **Host**: read the heads with `git bundle list-heads`; validate each name
   with `check-ref-format` and our charset, sanitising an odd name rather than
   refusing the work. Make a temporary bare repository whose
   `objects/info/alternates` names the person's object directory, `git bundle
   unbundle` into it, `update-ref` the validated heads, then fetch from it into
   the person's repository with `-c fetch.fsckObjects=true -c
   transfer.fsckObjects=true --no-tags --recurse-submodules=no
   --no-write-fetch-head` into `workspace/<id>/<branch>`. A repository that
   started from a `workspace/...` branch keeps that name, so the work
   fast-forwards it. A detached head lands as `workspace/<id>/HEAD-<short>`. A
   collision takes a `-N` suffix. A branch checked out in one of the person's
   worktrees is never updated.
4. Gitlinks the agent committed are refused for that repository (terminal, its
   bundle kept). Committed bare-repo layouts and hook manager configs
   (`.husky/`, `lefthook.yml`, `.pre-commit-config.yaml`) go to `Review`.
5. Pins and overlays are removed only after every repository has landed or
   ended terminally. `Return` returns the partial result beside an error and
   can be called again. `Abandon` ends a place whose repositories keep failing.

`FetchBundle` (bringing a bundle into a place) uses the same quarantine path.

## Recovery

- The manifest is written first, with fsync, under the state directory, and
  updated before each pin, clone and volume. It records the container id, the
  image content id, runtime, user, limits and every mount (object directories
  included).
- `checkout.Sweep` drives recovery: take the manifest lock, `container.Attach`
  the recorded id (takes the container lock), recover, `Close` (which also
  stops an egress sidecar). `container.Sweep` never handles checkout places.
- Container running: resume at step A. Container gone: use the saved bundles,
  per repository, and rerun the pack under `container.Run` for the rest.
  Ignored-directory overlays are remounted when their volumes survive;
  otherwise their worktrees are reported in `LostWorktrees`.

## Parts

- P1: root `Maker` types (`maker.go`), docs, no behaviour.
- P2: `checkout` package: walk, plan, host git runner (the env above).
- P3: host side: manifest + lock, clones and pins, quarantine fetch, branch
  naming, discards, review.
- P4: docker backend: `container.CheckSource`, `container.Attach`, overlay
  volumes, pack steps A and B, recovery; docker-tagged tests for a crash at
  each step, a forking agent and a dirty tree the agent never touched.
- P5: the Maker over docker, with `Fetch` through `container.FetchRunner`.
- P6: docs: README, AGENTS.md module list, CHANGELOG. No release mechanics:
  `checkout` is in the root module (`TestImportBoundary` lists it).

Tests for P2-P3: a globally excluded file never reaches the place; a bundle
whose tree holds `.git/config`, `.GIT`, `.git `, `git~1` or `.git.` is refused
on both fetch paths; the agent's `git init` inside a repo does not refuse its
return; resume from `workspace/...` fast-forwards.
