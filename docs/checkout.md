# Checkout: turning a place on the computer into a workspace

This note is the design of the root `Maker` contract and of the `checkout`
package, which implements it over `container`. Like `container`, `checkout`
uses the standard library alone (it runs the git and docker command lines), so
it is a package of the root module, released with it, not a nested module. It was settled in four review
rounds. The workspace offering plan (dax `docs/plans/proposals/workspace-offering.md`,
sections on checkout and the Maker) is its source.

## What it does

A person points at a location: one repository, or a folder holding several
(such as a workspace of sibling repositories). `Make` builds a place that
holds clones of the repositories and an overlay of everything else, runs it in
a container (with no network by default), and returns what the place is. The agent works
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
const ModeClone MakeMode = "clone" // the default
const ModeRW MakeMode = "rw"
var ErrModeUnsupported = errors.New("agentworkspace: mode not supported")

type MakeRequest struct {
    Location   string            // absolute host path
    Mode       MakeMode          // "" means ModeClone; ModeRW is rw mode (below)
    Image      string
    Runtime    Runtime           // the place statement's Runtime type
    Limits     MakeLimits        // {CPUs float64, MemoryBytes int64, PIDs int}; the root's
                                 // Limits is the place statement's, with a Source
    Ecosystems []string          // names from the maker's config
    Labels     map[string]string
    From       []ResumeFrom      // resume earlier work
    Workdir    string            // where the person started, relative to Location;
                                 // the offering's working directory in the place
}
// Check refuses: a Location not absolute and clean; an unknown mode; negative or
// non-finite limits; a Runtime that is not "" or a docker runtime name of the
// family runc, runsc or kata (RuntimeFamily; the name's characters are letters,
// digits, '.', '_' and '-'); a From or
// Workdir path not local and clean; an empty or repeated ecosystem. A caller
// started inside a repository resolves its top as the Location (and shows the
// person that wider grant), passing the subdirectory as Workdir.
// Path relative to Location. Each is validated against the person's repo
// (the branch exists there) before anything is made.
// DockerOptions.MaxLimits are the maker's ceilings on a request's limits: a request
// asking for more in a field is refused, naming the limit, before anything is written;
// a zero field is no ceiling, and NewDocker refuses a default Limits over a ceiling.
type ResumeFrom struct{ Path, Branch string }

type Made struct {
    ID         string
    Descriptor Descriptor
    Place      Place
    Repos      []Repo
    DeepDirs   int                  // directories past the walk depth, counted, not walked
    FetchHosts map[string][]string  // ecosystem -> hosts, from the maker's config at Make (manifest fetch_hosts)
    Notes      []string             // overlays left out, files not copied, a resume branch gone
}
type Repo struct {
    Path       string // relative to Location; "" or "." for the Location itself
    Head       string // start oid
    Branch     string // start branch, "" when detached
    Remote     string
    Unclonable string // reason, when the repo could not be cloned (ignored ones only reach here)
    ReadOnly   bool   // an ignored unclonable repo, bound read-only
}

// What the model may ask through box_fetch: never commands, hosts, env or host
// paths. The maker builds the fetch.Job from its own ecosystem config
// (Ecosystem.Dependencies(dir, add)). Dir must lie inside a cloned repo.
type FetchRequest struct {
    Ecosystem string
    Dir       string   // relative to Location
    Add       []string // packages to add, as the ecosystem names them
}
type FetchResult struct {
    Ran    bool
    Failed string   // why, when it did not land
    Exit   int
    Output string   // the last fetch.MaxOutput bytes
    Files  []string // brought files, relative to Location; no staging path
    Diffs  []FileDiff // unified diff of each brought file against its start-head content; each cut at 16 KiB, all at 64 KiB
}
type FileDiff struct {
    Path string // relative to Location; "" on the line "[more diffs not shown: K files]"
    Diff string
}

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
    Clone              string // host path of the kept clone, when its commit or pack failed
}
type DiscardList struct {
    Items []Discard // capped
    Total int
    Bytes int64
}
type Discard struct{ Path string; Size int64; Kind string } // Kind: file, dir, link, deleted, unreadable
type ReviewItem struct{ Path, Reason string } // gitlink, bare-repo layout, hook manager config

type PlaceStatus struct{ Repos []RepoStatus }
type RepoStatus struct {
    Path, Head, Branch string
    Dirty              int // changed or untracked paths
    Ahead              int // commits past the start oid
}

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

Network is a request field, `MakeRequest.Network`: none, or allow with hosts.
The request's network must be one the docker maker's `Networks` lists (none
alone by default), or the request is refused before anything is written. An
allow network needs the maker's `PlaceProxy`, the egress sidecar the place's
container goes through, and the maker refuses an allow network it was given no
sidecar for. The place's network is recorded in the manifest and in the place
statement. A rerun's one-shot container is always network none, whatever the
place's network was, and a fetch reaches its hosts through its own runner,
never through the place's network. User, env and the read-only offering binary
stay options of the docker maker's constructor, not request fields, so a
request stays serialisable and a caller cannot widen them.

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
  small ignored files (`.env` included) under #283's limits and overlay cap
  (`prepare.go:39-43`), less those `DockerOptions.LooksSecret` leaves out, and
  pinned in the person's repository (`refs/workspace-pin/<id>/...`) until its
  return lands.
- A clone holds the history of the commit it starts at and the start tree, in
  one pack of its own, and borrows no objects: the person's object store is not
  in the place, so other branches, stashes and dropped commits cannot be read
  there. A branch, remote branch or tag whose commit that history does not hold,
  such as an `origin/main` ahead of the start, is left out; `Made.Notes` names
  the first few, and the manifest them all as `refs_left_out`.
- `LooksSecret` does not reach files inside a directory that is ignored itself
  (`node_modules/p/.env`), a repository that cannot be cloned, which is bound
  whole, or a persistent place made before it was set.
- The place's state directory also holds `pin/<clone>.git` for each clone: a
  bare repository, written by the host before the place starts and never
  after, that keeps the clone's start tree as `refs/pin/start`, so the
  person's start content is somewhere the place cannot write. The manifest
  marks it `pin`, and `pin_from` when the clone was resumed with `From`.
  `docs/derive.md` says what reads it.
- When the Location is not itself one repository, the place gets an overlay of
  the Location (#283 `prepare.go:215-224`) with the clones mounted over it.
  `Discards` lists that overlay's upper directory only, without following
  links.
- `CheckOverlayHost` and `CheckOverlayPath` are kept.
- The docker backend creates and removes its own overlay volumes (port of #283
  `overlay.go`). Every lower directory and the Location pass
  `container.CheckSource(path, lockDir)`. `Make` refuses a Location that
  equals, holds or lies under the state directory or the lock directory, and
  refuses a remote docker endpoint before any volume is made.
- The image needs `sh` and `git`; `Make` checks them. The real `sleep`'s PID is
  recorded at `Make`, before anything else runs in the place.
- The harness pulls or builds the image before `Make`; `Make` never pulls. An
  image the host does not hold is refused before anything is made, since
  `ImageDigest` does not pull.

### Caches

- `Make` resolves each cache of the ecosystems the request names (`ecosystem`
  `ResolveCacheDir`, or the `ResolveCache` a test gives) and records it in the
  manifest's `Caches`, in clone and rw mode, before the container is made. A
  record gives the ecosystem, the cache's name and access, its host directory
  (`HostDir`, `HostMissing` when it does not exist yet), the container path
  the place sees it at (`PlacePath`, as `ecosystem.Member` states it) and the
  variable that names it (`Env`).
- A cache is never in the manifest's `Mounts`, so a rerun's one-shot, which
  mounts only `Mounts`, never has one. The place's container takes the caches
  (`makeCaches`, in `cachemount.go`), each as it is recorded:
  - a per-place cache is a directory under the place's state directory
    (`caches/<ecosystem>-<name>`, mode 0700), bound read-write at its place, and
    `Dir` names it;
  - a shared cache with `overlay` is an overlay volume over its host directory,
    mounted read-write at its place, with no metacopy; `Volume` names it. When
    the host directory is missing, the overlay's lower is an empty directory
    under `caches/<ecosystem>-<name>-lower`, which `Dir` names. The volume's upper
    and work directories are under the place's overlays directory, so removing the
    overlays removes them. In a derived place and in a plan's containers the
    overlay may have a second lower directory above the host's, what was fetched
    (see Fetch, "Kept for runs and derived places"):
    `lowerdir=<kept>:<host>`, which is why neither path may hold `:`, nor
    `\`, which overlay reads as an escape (`CheckOverlayPath`);
  - a shared cache without `overlay` is a read-only bind of its host directory,
    and is skipped (`Skipped`) when that directory is missing.
- Overlays need dockerd running as root on this machine. Where they are not
  available (rw mode checks it for its caches; clone mode has already failed
  without them), an overlay cache is a read-only bind of its host directory
  instead: `Fallback` gives the reason, and the Make's notes say the cache is
  read-only in the place. A missing host directory is skipped then.
- A cache under a home (`under`, cargo's registry and git under `CARGO_HOME`) is
  mounted at its place below that home. The home gets a tmpfs first, mode 1777,
  so docker does not make the home's directory root-owned, and the cache mounts
  come after it. The tmpfs is not in the manifest's `Tmpfs`: a rerun mounts no
  caches, so it has no use for it.
- The place's variables are set for the container and the after-fetch steps
  (`cacheEnv`): each recorded ecosystem's offline variables, with `{home}`
  expanded, and each mounted cache's variable (`Env`) set to its place path. A
  cache under a home sets no variable of its own, since its variable names the
  home that the offline variables set. A variable that two of these set to
  different values, or that the maker's environment sets to another value, fails
  the Make before any container is made, and names both sources.
- The place can read whatever the shared caches hold (private modules, URLs with
  tokens), read-only. For pnpm the place can read the whole of the host's pnpm
  cache directory too (names of private packages, and what `pnpm dlx`
  installed), as it already reads the store. With pnpm 11 and later the place
  does not find the shared store and metadata, so the offline install after a
  fetch cannot succeed there yet.
- What a fetch brought into a staged cache is planned on the host
  (`planIngest`, in `ingest.go`) and packed as one tar stream
  (`writeIngestTar`). The planner takes only the caches the place mounts
  writable (a per-place cache or an overlay; a read-only fallback or a skipped
  cache is left out), and walks each one's staged directory `staging/<name>`
  alone, through an `os.Root`. The staging directory itself is never walked,
  and a staged cache that is a link or not a directory brings nothing and is
  marked incomplete. The rules:
  - nothing is followed. Every entry is checked with `Lstat`; a link is kept as
    a link, its target read with `Readlink` and its content never read. An
    absolute target `/fetch/staging/<name>`, or one under it, is rewritten to
    the same path under the cache's place; any other target is kept as it is.
  - only regular files, directories and links come in. A FIFO, a socket or a
    device is left out, and a name with a control character or invalid UTF-8
    too; either marks the cache incomplete with a note. A file is opened with
    `O_NOFOLLOW|O_NONBLOCK` and must be the regular file that was checked.
  - modes are forced: a directory is 0755; a file is 0755 when any execute bit
    is set, else 0644. Every entry is owned by 0:0 with no user or group name,
    since the in-place step runs as the place's user.
  - bounds: 8 GiB of file content and 500000 entries (directories, files and
    links) across the plan, counted before anything is written. Past one, the
    ingest is refused with the cache and the bound named, and nothing is brought.
  - `replace` patterns name the paths an ingest overwrites rather than merges.
    `**` matches zero or more path elements, so `index/**` names `index` too,
    and any other element matches one element by `path.Match`. Cargo's
    `index/**`, uv's `simple-v*/**`, npm's `_cacache/index-v5/**` and pnpm's
    `metadata*/**` and `v*/metadata*/**` (its `metadata` cache, the whole of
    pnpm's cache directory, from which an offline install resolves versions)
    are the shipped ones. Every other entry is kept, and written only when
    absent in the place.
  - one tar per cache (`writeIngestCacheTar`): `entries`, one line `k <path>`
    (keep) or `r <path>` (replace) per entry in walk order (parents first, each
    subtree contiguous at every depth), and `data/<path>` for each entry. The
    cache's place is not an entry. A file whose size changed after the plan is
    an error.
  - the in-place step that applies it is `IngestScript` (`ingest_place.go`),
    run in the place with the cache's place path and a random token. It never
    follows a link; see its doc for the rules. A fetch runs it (see Fetch).
- The host side refuses a directory that is the root, holds the home directory,
  or overlaps the location, the state directory, the lock directory or a
  planned mount's host source. A directory that exists is also checked by
  `container.CheckSource`. A missing one is checked by its path alone. A
  directory inside the home or under `/tmp` is fine on the host side.
- The place side refuses a path that is the root, holds the place's home
  (`/home/agent`), is or lies in `/tmp` or a system tree, overlaps a planned
  mount's container target, or overlaps another recorded cache's place. A
  path inside the place's home is fine.
- A cache that does not resolve, or that a check refuses, is recorded with its
  reason in `Skipped`. `Make` never fails because of a cache, and each skipped
  cache gets a note in both modes: `cache <ecosystem>/<name> is not mounted: <reason>`.
- A cache holds no work, so it is removed at every end of its place, whatever
  else is kept: a return or an abandon (clone and rw, and the abandon of an rw
  place whose work is not packed), a sweep that finishes either, a rerun, and a
  failed Make (`unmake`). `removeCaches` (`cacheremove.go`) does it once the
  container is gone, before any overlay is judged. For each cache it removes the
  overlay volume the record names (`docker volume rm`; one already gone is not an
  error), the upper and work directories of that overlay, and the cache's own
  directory (`Dir`: a per-place cache, or an overlay's empty lower). A shared
  host directory is never removed. The record's volume must be named after the
  place's container, and its directory under the place's `caches`, or nothing is
  removed for it. In rw mode the caches are removed after the safety scan (the
  identity check and the disabling of the session's git entries), and a removal
  failure is reported for a retry.
- So a cache is never kept with work: a return or an abandon that keeps its
  state directory, or an outside overlay with unsaved work, keeps no cache
  volume, upper or directory. `Removed` is set in the manifest, so a second
  removal does nothing for a cache already removed.
- A cache is never in `Discards`: a place's discards list its outside overlay
  alone, and no cache overlay is that overlay.

## Host git

Host git never runs in a clone after the place has started. Before start,
`Make` runs it only in clones it made itself and in the person's repositories.

Every host git call strips every inherited `GIT_*` variable, keeps the person's
`HOME`, `XDG_CONFIG_HOME`, global and system config (excludes, lfs filters,
identity and `safe.directory` come from there), and sets:
`GIT_TERMINAL_PROMPT=0`, `GIT_ASKPASS=/bin/false`, `GIT_PAGER=cat`, `LC_ALL=C`,
`GIT_OPTIONAL_LOCKS=0`, and `-c core.fsmonitor=false -c core.hooksPath=/dev/null
-c core.sshCommand= -c protocol.ext.allow=never`.

A host git call over a tree an agent wrote runs with none of the person's
configuration (`Git.NoPersonConfig`: no global or system file, no attributes
file of theirs), because git applies the clean and smudge filters and a
long-running filter process on checkout, add, status, diff and update-index,
and a driver the person's configuration defines would run on the host over the
agent's files. The checkout of a resume branch's tip, and the index and tree
calls that follow it in `Clone`, are such calls, so a resumed place gets a file
a filter keeps, such as one kept by lfs, as it is stored. So is the recomputing of
the start tree of a resumed repository that holds nested clones (`add -A`
reads the tree's content). The person's own tree, which is not an agent's, is
still read and checked out with their configuration. In rw mode no host git
call reads or writes the agent's work tree content: `Make` reads the person's
tree before the place exists, and the return's host git calls only move refs,
reset the index to HEAD without reading files (`reset --no-refresh`) and compare
the index with HEAD (`diff --cached`), so no filter driver runs; the agent's
files are read by git inside the place, which has none of the person's
configuration. A test pins it (`TestRWMakeAndReturnRunNoFilterDriverOverTheAgentsWrites`).

## Return

A harness closes its own connection to the place before it calls `Return`;
nothing the place runs after `Return` starts is carried back. Every `Return`
stops the place first while its container is live, whatever is already packed,
so a return that must be tried again stops it again. The manifest's
`Returning` flag is set before the first kill and stays set until the place
ends: `Fetch` refuses a place with it set (`checkout: place <id> is being
returned`).

A container the maker has closed, that docker reports stopped, or that docker
does not hold has no processes to kill, so the return skips the kill. It lands
the bundles already saved, and packs again each repository not yet packed, in
fresh one-shot containers over the place's volumes (the rerun, below). A
container docker does not hold is gone only on this machine, so the docker
endpoint is checked as local before that is believed; a remote endpoint refuses
the return before anything is touched. `Abandon` begins the same way, but it
sets `Abandoning` in the manifest before it packs anything, so a crash in the
middle leaves a place that a sweep abandons, never returns. A pack that fails
is noted, and the abandon goes on.

1. **Step A** (one `ExecStream` script, timed out, output capped): SIGSTOP
   every process except PID 1, the recorded sleep and itself, then SIGKILL,
   waiting 0.1 s for the kill to land, rescanning until two clean passes in a
   row, each begun by its own freeze. A pass that finds only zombies is clean
   too, but the script exits on one only after 20 such passes have gone (a
   zombie cannot write), so a zombie holds it for at most 20 passes unless it
   is reaped first; at most 100 passes. Then, per
   repository, with `-c core.hooksPath=/dev/null -c core.fsmonitor=false
   -c commit.gpgsign=false`, in clone mode (rw mode commits nothing, see Return
   in rw mode): compare the main worktree with HEAD's tree, and
   with its start tree while HEAD is still the start head; compare each added
   worktree with its own HEAD (assume-unchanged handled as `TreeOf` does).
   Where a tree differs from both, leave new nested repositories out of the
   index and commit what is left with the repository's identity or
   `agentworkspace`, so an agent's commit undone in the files is committed as
   the undo. A detached worktree's HEAD gets a temporary ref
   (`refs/workspace-detached/<n>`) so step B bundles it. A repository whose
   line says it failed is tried once more, alone, in a second run of the script;
   only that second failure is recorded, and its error is the one the return
   reports. If that run does not finish (another exit status, or cut output),
   its repositories stay uncommitted and the next return commits them; the first
   run's results for the other repositories are kept.
   If the kill cannot finish (pids limit full, 100 passes), cannot start, or
   does not exit 0, `Rerun` is recorded in the manifest, the container is closed
   (removed, with its egress sidecar), and the pack reruns in one-shot containers
   (`container.Run` and `RunStream`) of the recorded image, with the place's
   mounts, no network and no sleep process, over the same volumes. A volume
   docker no longer holds is not mounted (docker would make it empty), and the
   worktrees under it are reported lost, as are the worktrees under `/tmp`,
   which a fresh container lacks. The manifest does not list worktrees, so they
   are read from each clone's `.git/worktrees`, never through git.
2. **Step B** (per repository with a ref that moved, decided per ref as
   `branchback.go:246-316` does; timed out): `git bundle create - --stdin`
   with the moved refs and a `^<oid>` line for every start ref's target, streamed into a temporary
   file in the state directory, renamed when complete. `MaxBundle` (default
   2 GiB) cancels the exec. A failed pack keeps the volumes.
3. **Host**: read the heads with `git bundle list-heads`; validate each name
   with `check-ref-format` and our charset, sanitising an odd name rather than
   refusing the work. Make a temporary bare repository whose
   `objects/info/alternates` names the person's object directory, `git bundle
   unbundle` into it, `update-ref` the validated heads, and refuse the
   repository there if a commit adds a gitlink at a path that had none at its
   start (moving an existing submodule pointer is normal work). Then fetch
   from it into the person's repository with `-c fetch.fsckObjects=true -c
   transfer.fsckObjects=true --no-tags --recurse-submodules=no
   --no-write-fetch-head` into temporary refs, and land each with `update-ref
   <name> <new> <expected old>`, fast-forward only (`branchback.go:414-486`),
   as `workspace/<id>/<branch>`. A branch named in `From` keeps its name, so
   the work fast-forwards it; any other `workspace/...` name is nested as
   usual, so an agent cannot move another session's branch. A `From` branch
   the person deleted meanwhile lands aside under `workspace/<id>/<branch>`,
   with a note. A bundle that fails `list-heads` is terminal (the place's own
   pack made it). An `unbundle` failure is terminal when git's message refuses
   the bundle (a pack cut short, a bad header) and retryable otherwise (disk,
   I/O). A fetch failure is terminal only when fsck refuses the work, and
   retryable otherwise (disk, ref locks, context). A detached head lands as
   `workspace/<id>/HEAD-<short>`. A collision takes a `-N` suffix. A branch
   checked out in one of the person's worktrees is never updated.
4. A refused repository is terminal. Committed bare-repo layouts and hook manager configs
   (`.husky/`, `lefthook.yml`, `.pre-commit-config.yaml`) go to `Review`.
5. Pins and overlays are removed only after every repository has landed or
   ended terminally. A terminal repository with a bundle keeps the bundle and
   its pins (gc would otherwise drop its prerequisites) until the person removes the
   place's directory: `pins/<id>.json` in the state directory says where they are, and
   the next `Sweep` deletes them, and keeps the record while git cannot read the
   repository, which may be on a disk that is not mounted; one whose commit or
   pack failed keeps its clone and overlays too, whether or not a bundle of
   its earlier commits was made (test: a failed commit after agent commits
   keeps the clone). `Abandon`
   keeps the same. `Return` returns the partial result beside an error and
   can be called again. `Abandon` ends a place whose repositories keep failing.

`FetchBundle` (bringing a bundle a box host made into the person's
repository, #283 `checkout.go:507-554`) uses the same quarantine path.

`box_fetch` shows a diff of what it brought. The content at HEAD is read from
the person's repository at the start commit, or through exec in the place,
never with host git in the clone.

## Fetch

`Fetch` brings files that an ecosystem's dependency step changes into a place,
as `box_fetch` asks. The model names an ecosystem, a directory and the packages
to add (`FetchRequest`); it never names commands, hosts, environment or host
paths. The maker builds the request from its own config:
`Ecosystem.Dependencies(dir, add)`, where `dir` is the directory relative to
the top of the repository that holds it.

- **Ecosystems.** `DockerOptions.Ecosystems` holds the maker's ecosystems. Make
  records the names a request gives in the manifest (`ecosystems`) and refuses
  a name the config does not hold, or an ecosystem that cannot fetch. Each
  one's hosts are the hosts of its request with no packages added, and they
  are `Made.FetchHosts` and the manifest's `fetch_hosts`. A fetch reaches only
  the hosts recorded for its ecosystem: a request's hosts are cut to them, so a
  config change after Make cannot widen the place, and an ecosystem with none
  recorded is refused.
- **Refusals.** A request that does not `Check` is an error, as is a place
  that is being returned, abandoned, ended or not made, and an ecosystem the
  place was not made with. A directory that no clone holds is a result with
  `Failed` set and no error: one in no repository, in an unclonable repository
  (the manifest's `unclonable`), or in a directory the repository ignores, which
  is an overlay. The clone of the longest repository path that holds the
  directory takes the fetch.
- **The snapshot.** The preparation reads the clone, its files as the place
  has them now, through an `os.Root` on the clone, so a link does not lead out.
  Each file's content at HEAD is read from the person's repository at the
  repository's start head, with host git (`ls-tree` and `cat-file`); host git
  never runs in the clone. The walk skips `.git` and the directories the
  ecosystems name (`Ecosystem.Dirs`), those of all of `DockerOptions.Ecosystems`
  and not only of the one that fetches: `never` at any depth, `only_tracked`
  unless HEAD tracks a file under it. The request is prepared in a fresh directory under
  the place's scratch directory, which is removed when the fetch ends, unless the
  request named caches (see below).
- **The run.** `DockerOptions.FetchRunner` runs the commands. By default it is a
  `container.FetchRunner` over the docker seam, in the place's image, runtime,
  user, limits and temporary filesystems. It reaches the fetch's hosts through
  `DockerOptions.FetchProxy`, which has no default: without it a fetch that
  names a host is an error from the runner, not a result.
- **The bring-back.** The files the fetch changed come back into the clone
  all or nothing (`fetch.Fetch`). `Files` names each one relative to the
  location: the repository's path joined with the file's path in it.
- **After the fetch.** When the fetch landed, the ecosystem's after-fetch steps
  run in the place, through the live container's `Exec`: `/bin/sh` with the
  `PATH` the image sets (read at `Make`, recorded as `image_path`; the fixed
  system `PATH` when the image sets none), running each command as `"$@"`, with the offline
  variables (`{home}` expanded to the place's home), from the directory. A step
  that fails sets `Failed` to its command, and `Exit` and `Output` are that
  step's; `Ran` stays true, since the fetch's commands did run.
- **Result.** `Ran` is whether the fetch's commands ran. When one exits
  non-zero, `Failed` names it with its exit status, and nothing is brought back.
  `Output` is the last `fetch.MaxOutput` bytes.
- **Caches are brought in when the fetch landed.** After the files come back,
  and before the after-fetch steps, each cache the request named is brought
  into the live place by `IngestScript`, run through the container's `Exec` from
  `/`, as the place's user, with the cache's staged tar on standard input and a
  fresh token, within `IngestTimeout` (10 minutes by default). A cache the place
  does not mount writable (read-only, removed or skipped) is refused with its
  reason when the fetch staged something for it; with nothing staged it gets a
  note and no error, and the other caches are still brought. A cache the place
  records none of, one its ecosystem came to have after the place was made, gets
  a note and no error too, whatever was staged for it. A failed step, or a refused cache, sets
  `Failed` to `bringing caches in: ...` (`the image has no tar` for exit 3),
  keeps the files brought back, runs no after-fetch step, and the caches
  brought before it stay. The cache's tar ends with an empty `end` entry after
  all its data, and the in-place step (exit 6) installs nothing from a stream
  that lacks it, so a cut-off stream brings no entries. A retry is a new fetch, which stages and brings its
  caches again; nothing a failed fetch staged is kept, since its scratch
  directory is removed on every path.
- **Kept for runs and derived places.** A plan's containers and a derived
  place lay their shared caches over the host's directory, and never over
  what the place itself wrote, which the agent can write. So what
  `IngestScript` brought into a shared overlay cache is also written, on the
  host, to `fetched/<ecosystem>-<cache>/` in the place's state directory, by
  the same rule: a file or link is written where there is none, or a
  `Replace` pattern names it; one the host's cache holds is left out unless
  replaced, and a lookup there that fails counts as not held. A file is
  written apart and renamed into place, never written over. Per-place caches
  are not kept, since a run's start empty.
  - **What the layer is trusted as.** It holds what the fetch's commands
    staged from the agent's manifests, not what the place's processes wrote.
    A `Replace` entry in it stands before the host's index for the runs and
    derived places, for as long as the place lives.
  - A run and a `Derive` copy `fetched/` while they hold the source's turn,
    which a fetch holds too: directories made, files hard linked (copied
    where a link fails), links made again. A later fetch does not change what
    they mount.
  - A run lays its copy over the host's cache in the build step and every run
    command. A derived place mounts its copy, `fetched-mounted/`, and adds its
    own fetches to a second, `fetched/`, which starts as links of the first
    and is what its runs and the places derived from it get.
  - A baseline gets none, and a cache that is read-only for want of overlays
    has none.
  - It goes when the place ends, with its scratch and runs, once its
    container is gone, also where the state directory stays for held or
    unreturned work. A rested derived place keeps it, and reopening it mounts
    the same `fetched-mounted/`. A persistent place found again keeps what its
    earlier sessions fetched. A place made before this has none and works as
    it did.
  - The disk holds a second copy of what was fetched: bounded for each fetch
    by `ingestBounds`, not across fetches. A failure to write it does not
    fail the fetch: the cache's `Notes` say the place's runs lack some of it.
  - Each run links the copy and removes it, which costs about 2 s for 50,000
    files (ext4, measured once), and the linking holds the source's turn.

## Reaching a place

A harness that runs a command in a made place over stdio asks the maker for
the command line: `ExecArgv(ctx, id, ExecRequest{Argv, Dir, Env, Interactive})`
returns the `docker exec` argv, which the harness starts itself.

- **What the line runs.** The command runs in the place's live container as
  the place's user, with the place's environment (the maker's and the
  caches' variables, and HOME) and the image's PATH, as an after-fetch step
  gets them. Its directory is the place's workdir unless `Dir` names one. A
  relative `Dir` is taken from the workdir, and an absolute one is kept; a
  directory outside the workdir's tree is refused, relative or absolute.
- **Env and stdin.** `Env` entries are added after the place's. An entry that
  names a variable the place sets is refused, naming the variable only. The
  `HUSKY=0` an rw place with husky has by default (rw mode, below) is not one
  of those: an entry's `HUSKY` replaces it. A `HUSKY` in the maker's
  environment is one, so an entry that gives `HUSKY` is then refused. The
  standard input is open (`docker exec -i`) only when `Interactive` is set;
  there is no terminal either way.
- **Refused.** An id that is not a place's form, an unknown place, a place
  that has ended, is being returned or was not made, a place whose container is
  not running, and a request with no argv.
- **Locks.** The place's turn is held only while the manifest is read and the
  container is checked, not for the life of the process, so the caller runs the
  argv after the call returns.
- **Ownership.** The argv names the host's docker, so a program keeps it in
  process and never offers it over a wire. The caller owns the process it
  starts: `Return` and `Abandon` end it with the container.

## Groups

`MakeRequest.Group` (`PlaceGroup`: the group's `Name`, the place's own `Member` name) puts a place on a network it shares
with the other places the same maker made for the same group. `DeriveRequest.Group` does it for a derived place, which
otherwise is in none, whatever its source is in. The maker refuses both unless `DockerOptions.Groups` is set; it is off by
default, since who may let places talk to each other is the person's to say.

**What a member reaches.** Every other member, on every port, at `<member>.internal`. Nothing else through
that network: it is made as a place's services' network is (`--internal`, an isolated gateway, no IPv6), so it has no
address of this machine on it, no route to another network and none out, and docker's resolver forwards no name from it.
Another group is another network, and another maker's group of the same name is one too: a maker's networks carry a scope of
its own, random at each `NewDocker`. A server in a member is reached only when it listens on all addresses (`0.0.0.0`).

**What it does not share.** What each member has besides stays its own. The egress sidecar of a member with network allow is
on that member's own network and never on the group's, so a neighbour has no path to it, and a member forwards no packets
between its networks (`net.ipv4.ip_forward=0`). Its services are on their own network too: a neighbour reaches the member, not its
database. The checks of a plan run are in no group. A member with egress has `.internal` in its `NO_PROXY`, so it reaches its
neighbours past its proxy, those that join later too. No service's name lies in that domain, so a member and a service may share a name.

**What it does not prevent.** A compromised member can attack its group: that is what a group accepts. Two members can also work together:
a program in one with egress can fetch for one without. That takes a program that chooses to, and a person who wants it
impossible gives the members of a group one network. A member cannot take another's name or address: a container holds no capability
(so no raw socket and no change to its interfaces), and a name another member has is refused before anything runs.

**Its life.** No process keeps the network. The first member makes it, and the last to leave removes it; a flock on the lock
directory's `groups` file is held around a join, until docker has made the container, and around a removal, so a
member that joins while the last one leaves never finds its network gone. `Sweep` ends the members a dead maker left,
which takes the network with the last of them, and removes one that no container is on (a maker killed between making
it and its first member). A place that rests leaves its group, since a stopped container whose network is gone never starts
again, and after `Reopen` it is in none, as its statement then says.

**Limits.** Clone mode only, and not persistent: an rw place writes the person's own tree, and a persistent one outlives the
session its group belongs to. Runtime runc only: docker answers a container's name lookups through a rule in the container's
network namespace, which gVisor's and Kata's network stacks do not see, so names would not resolve there.

**The statement.** A member of network none reports mode `internal`; one of network allow keeps `allow`. Both gain one note:
the group, the place's own name, how others are found and that a server must listen on `0.0.0.0`. It never names another member.

## Derived places

`Derive` makes a place from a snapshot of a running one, and `DockerOptions.MaxPlaces`
bounds how many places a maker holds. The design is `docs/derive.md`.

- `DockerMaker` is a `Deriver`. The source must be a running clone-mode place with a
  pin for each repository; a source in rw mode, one being returned or ended, one made
  before pins were kept, and one with nested repositories are `ErrNotDerivable`. A
  derived place can be a source. Limits and network are the source's or narrower
  (`ErrWider` otherwise). A request with a `Baseline` is refused for now.
- The snapshot of each repository is taken in the source's container (`snapshotRepo`),
  checked on the host into a kept quarantine (`takeBundle`) under
  `quarantine/<clone>.git`, and the clone is made from it with none of the person's
  git configuration over its tree. The derived place has its own pin repository, fetched
  from a copy of the source's that the snapshot takes, and its own pins in the person's
  repository (`refs/workspace-pin/<id>/`, the start head and the person's stash), so it
  needs nothing of the source once the snapshot is taken. Ignored files and files outside the repositories are not carried.
- Manifest members: a place's `derived_from` (where it came from; it decides nothing about
  its life) and `held_since`, and for a repository `pin`, `pin_from` and `snapshot`.
- `Return` of a derived place packs it as any place's, and then holds the work: each
  bundle is taken, with its objects checked, into `returned/<clone>.git`, which leans on
  the person's objects alone, and the heads are recorded in the manifest (`returned`) as the
  host listed them. No branch and no object is written to the person's repository. `ReturnedRepo.Held` says
  so, and `Branch` is empty. The place's container, volumes, clones and kept quarantine are
  removed; its directory, with `returned/`, `pin/` and the manifest, stays while work is held.
  The pins stay while work is held. `Abandon` of a returned derived place drops the work.
- `Bring(into, from)` brings the work a returned derived place holds into a running
  clone-mode place that holds the same repositories: the host bundles the held heads against
  the start head of `into`'s clone, writes the bundle into the clone's `.git/workspace-in/`
  through an `os.Root` (created exclusively and without blocking, so a link or a FIFO is
  refused), and the in-place git fetches it into the branches `brought/<from>/<name>`, moving none
  that the work does not contain. `Brought` lists them with the oids the host read from the bundle,
  and `from` is over once each is read back from `into`.
- `LandHeld(id)` (a `HeldLander`) lands the held work in the person's repository as a
  plain place's return does (`Land`, on `workspace/<id>/<branch>`, the snapshot commit
  included). A `Sweep` does so for work held longer than `RestingMaxAge`; it never drops
  held work, and it returns a place that rested that long, whose work the next sweep lands.
  `Return` and `Abandon` of a source change nothing about the places derived
  from it (`docs/peer-place.md`).
- A `Derive` keeps its snapshot bundles in `derive-tmp-*` under the state directory, locked
  for its life; `Sweep` removes one that no process holds. A `Derive` that fails after its
  container started removes the container, the volumes, the pins and the place.
- A `Derive` with a `Baseline` builds it first when `StateDir/baselines/<key>/` has no `done`
  (never while holding a place's turn or the state lock, and one build at a time in a maker). The
  key is the SHA-256 of each repository's path and pin tree, the image id, runtime, user,
  ecosystems and the baseline's commands (argument list, directory and environment, the environment
  sorted by name). The pin's tree is checked
  out apart from the pin repository with none of the person's configuration (`read-tree -u`
  through a temporary index), and the commands run in one container with no network over it, the
  per-place caches as `caches/<ecosystem>-<name>` in the baseline directory, the shared caches as a
  place has them over a fresh overlay that goes with the build, and a status directory the
  script writes each command's exit status to. A command that exits non-zero ends the rest but
  not the baseline; `result.json` records the statuses and `Derive` notes them. The output is
  `build.out`, bounded by `DockerOptions.MaxPlanOutput` (default 64 MiB). A source with a
  repository resumed with `From` has no baseline (`ErrNoPin`). The derived place's per-place
  caches are overlay volumes over the baseline's directories, made without metacopy, so the
  baseline is never written; its manifest records `baseline_key`. `Sweep` removes a baseline
  with no `done` that nobody holds, and a finished one that no place's manifest names once it
  is older than `DockerOptions.BaselineMaxAge` (default 24 hours; negative is no wait). A
  build that was killed goes with its container and its volumes, which carry the id that
  `building.json` in the directory names: the overlay directories are root's, so they are emptied
  through a container of the same image, as a place's are. When docker cannot remove one of them the
  directory stays and the next `Sweep` tries again. A baseline does not count against `MaxPlaces`.
- `Run(from, plan)` runs a plan over a snapshot of a running place. The tree is derived into a
  run directory of its own (locked, counted against `MaxPlaces`), the paths the plan removes
  and restores are laid out through an `os.Root` on each clone (restored from the pin, a
  symlinked parent replaced by a directory), and `Changed` is what differs from the pin outside
  `Restore`, by git on the host. The build step is one container with no network, the tree and
  `{out}` writable and the per-place caches over the baseline; each run command is a container
  of its own over a private overlay of the built tree (no metacopy), `{out}` read-only and
  empty per-place caches. Commands go one after another; a non-zero build exit does not stop
  the run step. A plan's commands are argument lists with their own directory (relative to the location, as the
  restore and remove patterns are) and environment.
  Each command's output is a file of its own (`build-<n>.out`, `run-<n>.out`, bounded together
  by the step's bound), and the regular files of `{out}` are kept in the
  place's `runs/<n>/`, and everything else the run made is removed at its end, also on failure.
  `DockerOptions.PlanTimeout` and `MaxPlanOutput` bound a run. Two runs on one place go one at
  a time.
- `MaxPlaces` (default `DefaultMaxPlaces`, 8) counts, from the manifests and under the state
  directory's lock, the places that are not ended and record a container, and every run
  directory, whichever process made them. A persistent place whose process exited counts, and so
  does a `Make` or a `Derive` that crashed early (the container's name is recorded before the
  container exists), until a `Sweep` removes it. A returned derived place that holds work has no
  container and does not count. `Make`, `Derive` and `Run` past it return `ErrTooManyPlaces`,
  which suggests a `Sweep`.
- A place keeps the output of its last `DockerOptions.MaxKeptRuns` runs (default 8); a run that
  keeps its output removes the older directories. Ending a place cancels its runs first, and a
  run that starts on a place being ended is refused.

## The tree's name

`Make` and `Derive` record each clone's `.git/info/exclude` text in the manifest
(`excludes`) before the place starts. `Tree(from)` (a `TreeNamer`) names the running
place's tree by those rules and the tracked `.gitignore` files, never the place's own
exclude file; `Run` reports it as `RunResult.Trees`, and a return reports the tree of
the head it carried as `ReturnedRepo.Tree`. A clone-mode return of a place with recorded
rules commits leftover work by the same rules, so a file hidden through the place's own
exclude file comes back. `DockerOptions.TreeTimeout` bounds a naming (`ErrTreeTooLarge`
is that time bound), and a place made before the rules were recorded is
`ErrNoTreeName`, as is one with a repository whose exclude text is over 64 KiB. Naming writes loose objects into the place's object store, which nothing
collects. The design is `docs/derive.md`, "The tree's name".

## Restore patterns and the pin

A plan's `Restore` and `Remove` use the root's `RestorePattern` grammar (`docs/derive.md`),
including `**/<glob>` (`**/*_test.go`) and `**/<dir>/**` (`**/testdata/**`). `Run` lists the
pin's tree (restore) or the snapshot's (remove) and filters by `Matches`. `Changed` lists
what differs from the pin and was not restored, so a new file that matches a restore pattern
is kept and listed. `PinHas` answers from the host whether paths are files in the pin, and
`KeptRuns()` says how many runs' output a place keeps.

## Persistent places

A place made with `MakeRequest.Persistent` lives across sessions, where the
default place is made per session and swept at the next start. Its manifest
records `persistent`, and `Made.Persistent` reports it. `Sweep` leaves a
persistent place whose container runs alone: it is listed `kept` with no
error, and nothing is attached, ended or packed. A persistent place whose
container is stopped or gone is finished as any place is: rerun when its
container is gone, returned or abandoned when its own call was. `Return`,
`Abandon`, `Status` and `Fetch` work on it as on any place.
`DockerMaker.Persistent(ctx, location)` finds the running persistent place
over a location, through a symlink to it too, and takes it into the maker, as
`Make` does. It returns false, with no error, when none runs, and an error
naming both places when two do. Until it is returned or abandoned, `Make`
refuses a place over its location, persistent or not, and a persistent `Make`
is refused over a place that is not persistent: the overlap is
`rwOverlap`'s, which names the place to clear, and says `Return, Abandon or
Sweep` for a persistent place whose container is stopped (Sweep clears it),
and `Return or Abandon` for one that runs.

A found place is the recorded Made: `Make` writes what it returned into the
manifest (`recorded`) when it finishes, and `Persistent` returns that, with
the same place statement (the tmpfs mounts and allowed hosts included), the
descriptor, the repositories, the notes and the workdir. Nothing is read from
the person's repositories, and the container is only checked to run, so a
repository in an unfinished merge is found too. A place made before the
record was kept has none, and `Persistent` refuses it, naming Return or
Abandon.

One holder at a time: the place's state directory is locked for the process
that holds it, so a second process that finds the place gets `ErrLocked`
until the first one exits or ends the place. The found place keeps the mode,
network and image it was made with; a caller compares them with what it
wants before it uses the place.

## Recovery

- The manifest is written first, with fsync, under the state directory, and
  updated before each pin, clone and volume. It records the container name
  before `New` and the id after, the image content id (before the first
  overlay volume is made, so a wipe after a crash can run through it), runtime,
  user, limits, every mount (an rw place's object directories included), `Returning` and
  `Abandoning` once a return or an abandon begins, `Rerun` once a return could
  not stop the place, and per repository its start refs, start tree, stash
  and pins, and whether `Make` finished.
- An unfinished `Make` is unmade (pins, clones, volumes, container removed),
  never packed. A container that exists but is stopped is removed and
  treated as gone.
- The manifest's `ended` field is set when a return or an abandon ends a place
  but keeps its state directory for the work kept in it; `abandoned` is set by
  an abandon, which also sets `ended`. A place ends only when its cleanup had no
  error. With one, its manifest stays unended, and the next return or sweep
  finishes the cleanup from it. A later sweep leaves an ended place alone.
- `checkout.Sweep` drives recovery. It walks the state directory's place
  directories in id order and skips a place the maker holds. For each other
  place it takes the place's turn, as `Return` does, then the state directory's
  lock without waiting, and reads the manifest. Each time it relocks it reads
  the manifest again, and keeps a place that was ended, abandoned or not made
  meanwhile. It reports one action:
  - `busy`: another holder has the lock, or another process holds the
    container's lock when the sweep attaches or removes it. Nothing is touched.
  - `failed`: the manifest cannot be read (nothing is touched), or the place
    could not be finished; the error says whether a later sweep can try again.
    Sweep goes on past a failed place and returns every result beside the
    errors joined.
  - `unmade`: the Make did not finish. The container is removed by name, whether
    it runs or is stopped, then the overlays, each clone's pins and clones, and
    the state directory. A state directory with no manifest that holds only its
    lock (a Make that stopped before its manifest was written) is removed and
    reported unmade; one holding any other file is `failed`. Sweep looks at one
    under the state lock, which a Make holds until its manifest is written, so
    it waits for a Make under way and does not take its place.
  - `kept`: the place is ended or abandoned. Nothing is done, so its bundles and
    clones stay for the person.
  - `returned`: the container runs. The place's return runs as `Return` does:
    attach the container, stop it, pack, land, end.
  - `abandoned`: the place's `Abandoning` is set, so an abandon began and did
    not finish. It is finished by abandoning, never by returning, as `Abandon`
    does, with the same fallback when the container is gone or stopped.
  - `returned`, for a container that is gone or stopped (a stopped one is removed
    first): the pack is rerun in one-shot containers, as Step A describes, and the
    place ends as a return does. A rerun that fails is `failed` with its error,
    and a later sweep runs it again.
  Each return or abandon a sweep runs reports its result in `Swept.Returned`,
  the partial one when it failed.
  `container.Sweep` never handles checkout places.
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
on both fetch paths; a new gitlink is refused and a moved submodule pointer
lands; resume from a `From` branch fast-forwards and an agent-made
`workspace/other/x` does not move `other`'s branch; landing refuses a branch
that moved meanwhile. P4: the agent's `git init` inside a repo does not
refuse its return; a detached worktree's commits come back.

## rw mode

rw mode gives the agent the person's own repositories to write. `Make`,
`Return`, `Abandon` and `Sweep` build it (`rwmake.go` and `rwreturn.go`,
below); `box_fetch` does not yet (rw RW3). Its plan is in `rwplan.go`, over
the person's tree before any place exists, with no docker:

- `FindGitDirs(root)` lists every git directory and `.git` entry under
  the root at any depth, ignored folders included, by git's own rule; it
  never follows a symbolic link, does not enter a git directory, and fails
  past 200000 directory entries of the tree.
- `EffectiveConfigPaths(ctx, g, repo)` names the tree paths the person's
  effective git configuration points at (`core.hooksPath`, `include.path`
  and `includeIf` targets, the default hook links that lead into the tree),
  read with host git through the safe runner. When `core.hooksPath` ends in
  an element `_`, as husky's does, it names the directory above too, wherever
  that lies.
- `PlanRW(ctx, g, root, cloned, unclonable)` returns an `RWPlan`: `Covered`
  (the cloned repositories' `.git` directories), `GitFiles` (the `.git` files
  of a clone or inside one, a generated file goes over each), `ReadOnly` (each
  repository rw does not clone, whole, every other git entry, each configured
  path, each clone's `.husky`, and the empty folders of submodules not checked
  out), `MountPoints` (each
  ancestor, parent first, so a rename cannot move a covered path), `Husky`
  (the husky directories held), `Identity` and `Refuse`. A symlinked `.git`
  or `.husky`, a configured path that is missing or a link, a hooks directory
  `_` whose parent is the location or the top of the repository that names it
  (husky's hooks would be at the top, which cannot be held alone), a submodule
  with no folder (`git submodule update --init` makes it), a `.git` file over
  4 KiB, a repository not cloned that is the location or holds a cloned one,
  and any failed walk or git call are refusals, not errors.
- A repository rw does not clone (shallow, unborn, unmerged and the rest of
  what clone mode binds read-only) is read-only whole, its `.git` included, so
  its `.husky` and its `core.hooksPath` are held. When it is a submodule of a
  clone, a generated file goes over its `.git` file, as over a cloned one's, so
  git works in the clone; it is given no pin, since nothing returns it. A linked
  worktree held this way keeps its own `.git` file, and git fails in it. A cloned
  repository inside a held one refuses rw mode: use clone mode. A `.git` entry
  the walk did not list as a repository, past its depth, has only its `.git`
  held.
- No mount is given twice. A read-only path inside another read-only path is
  left out, such as an include file in a hooks directory. A covered `.git`
  inside a read-only path keeps its own writable mount over it, as does a
  generated `.git` file (read-only), and a configured path inside that
  covered `.git` then keeps its own mount too. No mount point is made at or
  under a read-only or covered path: it would be writable there.
- `CheckIdentity(root, ids)` re-checks each git directory's device and
  inode and each `.git` file's content before host git runs in a
  repository again; any change or missing entry is an error that names it.

**Husky.** Git runs `core.hooksPath` on the person's machine. Husky 9 sets it
to `.husky/_`, whose small files run `.husky/<hook>`, and husky before 9 set
it to `.husky`. So an existing `.husky` at the top of each cloned repository is
read-only, whatever `core.hooksPath` says, and so is the directory above a
hooks directory `_` (husky in another directory), inside the location or
beside the repository that names it. A hooks directory `_` whose parent is the
location or that repository's top refuses rw mode: use clone mode. None is made
where there is none.

Holding the hook files keeps them as they are. It does not make the person's
next git command safe: husky 9 runs each hook with
`PATH="node_modules/.bin:$PATH" sh -e .husky/<hook>`, so even `sh` is looked up
in the tree's `node_modules/.bin`, which the place writes (an install does), and
a hook that runs the project's tools runs what the place left there. An rw place
that holds husky says so in `Made.Notes`. For git commands on their machine the
person sets `HUSKY=0` (`--no-verify` skips only some hooks) or uses clone mode.
- A place with such a directory has `HUSKY=0` in its environment, because
  husky's installer, which `npm install` runs, writes into `.husky/_` and
  would fail. A `HUSKY` in the maker's environment is kept instead, and an
  `ExecArgv` command that gives `HUSKY` is then refused. With the default
  alone, a command's `HUSKY` wins. Hooks are off in a place anyway.
- What breaks: a checkout, switch, stash, merge, pull or rebase in the place
  that changes a file in `.husky` fails with a read-only error. So does an
  edit to a hook. So does any write in a repository rw does not clone. On kata,
  a `.husky` that is a plain file refuses rw mode, as any read-only file in a
  writable directory does. The directory above a hooks directory `_` is
  read-only whole, however much it holds: a submodule, or a large directory such
  as `tools` for `tools/_`.
- What stays open: other hook managers' files that a hook reads from the tree
  (`lefthook.yml`, `.lefthook`, `.pre-commit-config.yaml`), and the scripts and
  files a hook calls, such as `package.json` scripts. A repository past the
  walk's depth has only its `.git` held, not its `.husky`. Where there is no
  `.husky` and no `core.hooksPath`, the place can make a `.husky`, whose hooks
  run only once the person installs husky. A hook changed through git plumbing
  lands in a commit, as clone mode's work does: the return writes no file in
  the tree, so it runs once the person checks that file out. A
  `core.hooksPath` that a conditional include sets is read only where its
  condition holds when the place is made, such as the branch then checked out.
  A person who needs these closed uses clone mode.
- A persistent place keeps the mounts and the environment it was made with. A
  place made before rw held `.husky` does not get it: return it and make a new
  one.

Host git runs in the person's repositories and in the place's new git
directories only. Making the place from the plan is `Make` in rw mode (below);
the return is the later stage.

**The place's own git directory (`rwgit.go`, `BuildPlaceGitDir`).** Built on
the host before the place starts, so no working tree or git directory a place
could write exists yet, and host git runs in the person's repository and in
the new directory only.
- `dst`, an empty directory in the maker's state, becomes the git directory
  the place mounts over the person's `.git`. Its `HEAD` is the person's: a
  `ref: refs/heads/<branch>` with that branch set to the person's commit in
  `dst`, or the detached commit. An unborn `HEAD` is refused.
- `objects/info/alternates` names the person's object directories (its own,
  then each its alternates name). The place mounts
  each read-only. `Alternates` returns them.
- The index is `read-tree HEAD`, run with `--git-dir=dst --work-tree=person`,
  so uncommitted changes show as modifications and the place's `status`
  sees the person's tree.
- `info/exclude` and the global excludes file are copied (a file over 1 MiB
  is refused, since a cut copy ignores other files); the global copy is named
  in `dst/config` by its place path.
- `config` is written from nothing: the repository format, `bare = false`,
  `core.filemode` and the person's `user.name` and `user.email` when set,
  `core.hooksPath = /dev/null`, `core.fsmonitor = false`. The person's own
  configuration is not copied.
- The start commit is pinned in the person's repository under
  `refs/workspace-pin/<place id>/<dst's base name>/start`, as `Clone` pins.
  `dst`'s base name is the pin's key, so the caller names each git directory
  uniquely, as `CloneDirName` does for clones.
- An error leaves `dst` empty and deletes the pin.

**Linked worktrees and submodules (`AddPlaceWorktree`, `AddPlaceModule`).**
Both add to a `PlaceGitDir` before the place starts, and each returns the
generated `.git` file that RW2b mounts over the worktree's or submodule's
own `.git`. The file names the place path, so it resolves once the place's
git directory is mounted.
- A linked worktree: `dst/worktrees/<name>` holds `HEAD` (the person's
  worktree HEAD, read from the person's `.git/worktrees/<name>`), `commondir`
  (`../..`), `gitdir` (the worktree's `.git` file) and an index read from
  that HEAD. The worktree's branch is set in `dst`, since the refs are shared.
  Its commit is pinned under the key `worktree-<name>`. The `.git` file must
  match the one on disk, and must name the person's worktree directory.
- A submodule: `dst/modules/<name>` is the same git directory as the
  person's own, built over the submodule's working tree and its
  `.git/modules/<name>` objects. Its pin is in its own repository. The `.git`
  file must name `.git/modules/<name>`.
- Each refuses before it writes anything it cannot undo; an error removes its
  directory and pin.

*Resolved in RW2b.* The person's object directories sit under their `.git`,
which the place's git directory covers, so mounting them at their own paths
would shadow `dst/objects`. Each object directory takes an `ObjectsMount`
slot, and `FinishForPlace` names the slots in
each git directory's alternates as the last host step before the place
starts. Host git runs over a git directory only before that. A submodule's
objects under `.git/modules` take slots the same way: `Make` reads the
alternates `AddPlaceModule`'s build wrote, so the builder's signature is
unchanged.

**Make in rw mode (`rwmake.go`, built).** A request in rw mode takes no
resume branch, and its checks are clone mode's. The plan runs over the
repositories clone mode would clone, and holds those it would not. Anything it refuses (a symbolic link
named `.git`, a configured path that does not exist, a `.git` file whose
owner has no git directory of its own) returns
`checkout: rw mode is refused for <location>: <reasons>; clone mode is the way`
before anything is written. Then:

- The manifest is written first with `mode: "rw"` and the plan, `Identity`
  included.
- Each cloned repository with a `.git` directory gets `gitdirs/<n>`, pinned in
  its own repository; each linked worktree and submodule gets a generated
  `.git` file in `gitfiles/<n>`.
- The container's mounts are sorted parent first, by depth then path: the
  location read-write at its own path; each mount point read-write, over
  itself; each covered `.git` read-write, from its `gitdirs/<n>`; each
  generated `.git` file read-only, from its state file; each read-only path
  read-only, over itself; then each object directory read-only at its slot.
  The container takes the mounts in the order given, so the sort is
  `Make`'s.
- The place statement says `rw: the person's tree is live and writable; not
  isolated`. `Made.Notes` says `rw mode: no overlays; the tree is live`: a
  `DiscardList` has no note field, so Discards returns an empty list.
- `Fetch` refuses an rw place with a not-built error. `Sweep` unmakes an
  unmade one: its git directories, pins and container. A made one is returned
  (below).
- A failed `Make` is unmade, as clone mode's is: nothing is left in the state
  directory, and each pin is removed.
- On kata, rw mode is refused before anything is written when a file would be
  mounted over a file inside a writable directory: `checkout: rw mode on kata
  would empty "<path>": ...`, naming the first such path. Kata truncates the
  host file when the container starts (measured on kata 4.2.0, runtime-rs, over
  virtio-fs), and a linked worktree's or submodule's `.git` file, or a
  read-only path that is a file, is such a mount inside the location. runsc and
  runc keep the file, and so does a directory over a directory or a file under a
  read-only parent. Clone mode mounts no file over a file in a writable
  directory, so it has no such refusal.

**Return in rw mode (`rwreturn.go`, built).** Return runs in this order:

- The place's processes are killed and its work packed in the place, as clone
  mode packs it. A container that is stopped or gone has nothing to kill, so
  it is returned only when its pack is done already; its container is then
  removed by name, after the endpoint check, as Sweep removes a stopped one.
  Otherwise Return fails with the not-recovered error and keeps everything: there
  is no rerun for an rw place. A kill that fails fails the return again, with
  the container running and the place held.
- A pack that fails does no host work: nothing is disabled, landed or moved,
  and the container keeps running for a return tried again.
- The return commits nothing in the person's tree in rw mode. The commit step
  (CommitScript, in rw mode, given the location as its second argument) compares
  each worktree with HEAD's tree and with its start tree, as in clone mode, but
  a worktree inside the location where the tree differs from both prints
  `left <dir>` instead of committing; a linked worktree the agent made outside
  the location (`git worktree add /tmp/x`), which goes with the place, is
  committed as clone mode commits it, so its work lands. A `left` worktree keeps
  its changes, and the real index is not read or changed. The host records that as `Committed`
  `left`, which is not a failure and is not work to land. The return gives a
  note for each such repository, `uncommitted changes are left in <path>, as
  the session left them`, and the repository counts as clean for pruning and
  unpinning, since its work is in the tree. Clone mode is unchanged.
- Uncommitted work stays in the tree. The landed branch holds only commits the
  session made. After HEAD moves to the landed branch (`reset --no-refresh`, a
  mixed reset that leaves the working tree alone), the tree shows the person's
  and the session's uncommitted changes as modifications against that branch.
  That is intended.
- Once the pack is done, the container is closed (`rm -f -v`, then its egress
  sidecar and network) before any host work, so the disable scan never runs
  while the container runs.
- Each git directory and `.git` file the plan recorded is checked against its
  identity (`CheckIdentity`) before host git runs in any repository. A
  mismatch refuses every repository: nothing lands or is unpinned, and the
  bundles, the place's git directories and the pins stay.
- Each git directory the return keeps is named in a note, with the warning
  that git must not be run in it: its config and hooks are written by the
  session. Paths in the notes are shell-quoted.
- The disable scan runs whether or not that check passes, since it only
  renames. It walks every directory under the tree (no entry limit; links to
  directories are not followed; a directory that cannot be read is a note),
  and disables each git entry the plan did not record with one rename: a
  `.git` directory's or bare-looking directory's `HEAD` becomes
  `HEAD.agentworkspace-disabled-<id>`, and a `.git` file, link or other entry
  becomes `.git.agentworkspace-disabled-<id>`. Nothing is moved whole. If that
  name is taken, the name gets 16 random hex characters after a `-`, a fresh
  draw for each try up to 16 tries, and the note names the one used; a rename
  that then finds its name taken (`ENOTEMPTY` or `EEXIST`) draws again, so
  nothing that is taken in advance can keep the disable from running. Every
  disable's target is settled, and its note written, in one manifest write
  before the first rename; the renames follow,
  and a rename that fails replaces its note with a failure, in one more write.
  The `mv` in a note restores the entry; a failure is noted with the
  repository git must not be run in. Every path and error text in a note is
  quoted (shell quoting for paths, `strconv.Quote` for errors), so no note
  holds a raw newline or control character. A directory whose mode blocks the
  scan's read, or the rename, is lifted for it: each directory from the root
  down to the one read or renamed in, that is a real directory (not a link)
  owned by this user, is raised to `0700` for that step and restored after it,
  also when it fails. A directory the user does not own, or whose chmod fails,
  is left as it is, and the scan notes what it could not read. A `.git`
  directory with no `HEAD` is not renamed, and a note says so. A bare-looking
  directory that the Make found in the person's tree (the place's
  `StartBareLike`, the same test) keeps its `HEAD`, since the person had it
  before the place. Make records each such directory's state (the kinds of its
  `HEAD`, `objects` and `refs`, and its `HEAD`'s content, read as data); a
  return whose state differs notes the directory as changed and not disabled.
- The work lands as `workspace/<id>/<branch>`, or `workspace/<id>/HEAD-<short>`
  for a detached start. The one exception is rw mode's start branch, below.
- What the place's own HEAD names decides where HEAD moves, for each of the
  person's worktrees (the main checkout and each linked one). The place's HEAD
  is read from its state directory as plain data, never by git: a file holding
  exactly `ref: refs/heads/<name>` or a full commit id. Anything else (a link,
  another ref namespace, other text, a missing file) leaves HEAD, with a note
  that says why.
- When the place's HEAD names the start branch, and the work it landed is a
  fast-forward of that branch, the branch itself moves to the work and HEAD
  stays on it: `update-ref` from the start commit, compare-and-swap, so a branch
  that moved since Make is not overwritten. The workspace branch the work landed
  on is then removed, and the note says the branch "moved to" the landed commit,
  a fast-forward. It needs HEAD still on the branch, the branch still at the
  start commit, the start commit an ancestor of the landed one, and nothing
  blocking HEAD (below). When one of those fails, the workspace branch is kept
  and HEAD moves to it as for any other branch, and the note gives the reason,
  for example `main moved since the place was made, so the work is on
  workspace/<id>/main`. A return tried again finds the branch already at the
  landed commit and says nothing.
- Any other branch the place's HEAD names moves the person's HEAD of that
  worktree to `workspace/<id>/<branch>`, the branch it landed on, when it has
  new work. A branch with no new work leaves HEAD alone, and the note says the
  place ended there with no new work, unless it is the start branch. A commit
  the place's HEAD is detached at moves a detached start's HEAD to that commit,
  when a detached head landed there. The first landed branch is never picked: a
  linked worktree's commit, or a commit on a new branch the agent switched back
  from, leaves the main checkout's HEAD where it was.
- HEAD (or the start branch) moves only when it still names the start, the
  index has no staged changes (submodule pointers included, whatever
  `.gitmodules` says), and no merge, cherry-pick, revert or rebase is in
  progress. The index is then reset without refreshing its stat information, so
  no clean filter runs on the agent's files. Otherwise HEAD stays, and a note
  gives the commands that move it.

Stashes. A `git stash` made in the place writes the place's own `refs/stash`,
so the person's uncommitted changes can sit there, out of their live tree. The
pack counts the place's stash list (StashScript, which prints
`stashes <count> <dir>`) and points each stash at a temporary ref,
`refs/agentworkspace-stash/<n>`, where n is its index in the list, newest
first. The bundle carries those refs; `refs/stash` itself is not changed. A
stash that was in the person's repository when the place was made (the
manifest's `start_stashes`) is theirs already, and is left out. The return lands
each new stash as `workspace/<id>/stash/<n>`, and its note for the repository
names the command that applies the newest, `git -C <repo> stash apply
workspace/<id>/stash/0`, and where the older ones are. A repository with new
stashes is not clean: its place git directory and its bundle are kept, even
when no branch moved. The count of new stashes is recorded per repository
(`stashes`), and the count the pack gives is only a check on it. A linked
worktree shares its owner's `refs/stash`, so only the owner, the main worktree
(or the first repository naming that git directory), packs and lands them; the
linked worktrees count none. One note names the owner's path.

**Abandon in rw mode** ends the place once its container is ended, and keeps
the state. A kill that fails, or a pack that fails or is not done, is the
unpacked path: the container is removed without a pack (`rm -f -v` stops its
processes), nothing is recovered, and the place is ended. A stopped or gone
container whose work is not packed is ended the same way, after the endpoint
check; so is one a crash left with its abandon begun, which Sweep finishes (see
Sweep below). In each of these, the notes say nothing was
recovered and where each thing is kept: every pin, every saved bundle and every
place git directory stays, and a new git repository the session made in the
person's tree is disabled. A changed identity
refuses the landings and the unpinning, keeps every pin, bundle and git
directory, and marks the place abandoned and ended; the note says the identity
changed and where each thing is kept. Otherwise an abandon is as clone mode's:
a clean repository is unpinned and its bundle removed, and the rest are kept.

The start trees are taken at Make into each place git directory, with the
person's object directories as alternates, so the person's object store gains
nothing. The pins are refs in the person's repositories, as clone mode's are.
A return keeps only the git entries of the repositories it keeps: each one's
git directory and generated `.git` file, and the owner's git directory that a
linked worktree's or submodule's `.git` file names.

Abandon lands nothing and moves no HEAD. A repository that is not clean keeps
its bundle and pins; a clean one is unpinned and its bundle removed. Its git
directories stay only for a repository whose work is in no saved bundle, whose
commit failed, whose refs were dropped, or that has stashes. A repository with
stashes keeps its place git directory and its bundle, and its note names the
directory and how to get the stashes: a `git fetch` of the bundle's
`refs/agentworkspace-stash/*` into `refs/heads/recovered-stash/*` when a bundle
was saved (run with `-c fetch.fsckObjects=true`), and otherwise only a copy of
the objects out of the directory, with care, since its config is the agent's.
A submodule's stashes are kept under its own place git directory, which is the
`modules/<name>` directory of its owner's git directory, and landed in the
submodule's repository; the owner's own stashes are landed in the owner's. An abandon that did not
pack a repository counts its stashes from the files (the stash reflog's lines, or a
`refs/stash` file or packed-refs line), read as data; that count includes the
person's own stashes, so the directory is kept when in doubt. A count that fails (a FIFO, a link or a file too large, as below) is unknown, not zero: the repository's git directory is kept, and a note says the count could not be made.

Every host read of a file the session wrote in a place git directory (the
place's HEAD, the stash reflog, packed-refs) is a read as data (`readPlaceFile`,
`rwread.go`). A stash count reads through a root at the place's own git directory,
`gitdirs/<n>`, with a submodule's `modules/<name>` as the path below it, so a link
the session planted there that leaves `gitdirs/<n>` is refused, not followed.
The file is checked with Lstat through an os.Root, opened without
following a link at its last element and without blocking on a FIFO, and checked
again once open. It must be a regular file of at most 1 MiB (16 MiB for
packed-refs). A FIFO, a device, a link, a directory or a larger file is an error,
and the stash count and the HEAD read give that error as their reason, not a
read.

Sweep returns a running rw place as above. A stopped or gone container whose
repositories are all packed is finished with no container. A stopped or gone
container whose place has `Abandoning` set, an abandon a crash interrupted, is
finished by abandoning, packed or not: the endpoint is checked, the container is
removed, and nothing is recovered, as `Abandon` does; the action is `abandoned`
with no error. One with unpacked work and no container and no `Abandoning` fails
with the not-recovered error, which names Abandon: Abandon ends such a place
without recovering anything, and everything is kept until then.

Status of a place held with no container says which of two cases it is. When its
work is all in saved bundles it says so and that Return finishes it. When its work
was not packed (its pack did not finish, or an abandon that could not finish holds
it), it says the work was not packed, is in no saved bundle, and that only Abandon
ends it and keeps the work. Otherwise Status needs the container.

One rw place per tree. Make refuses a location that overlaps the location of an
un-ended place, when either place is rw, with `checkout: "<location>" overlaps rw
place <id> at "<location>"; one rw place per tree; Return, Abandon or Sweep place <id>
to clear it` when the other place is rw, and
with `checkout: "<location>" overlaps place <id> at "<location>"; an rw place takes
its tree alone; Return, Abandon or Sweep place <id> to clear it` when the other is a
clone-mode place. Make takes the state directory's lock before this check and holds it until the new place's manifest names its location and mode, so two Makes over one tree cannot both pass it; a Make that cannot take the lock waits until its context ends. The state lock is a `lock` file in the state directory, flocked, so it holds on NFS, and Sweep and the overlap check skip it as they skip any file that is not a place. Overlap is equal, inside or
containing, as the state and lock directories are checked. Two clone-mode places
may overlap as before, and an ended place (returned, abandoned or otherwise
finished) is not counted, so a clone-mode place may be made over its tree. Make
reads each place's manifest from the state directory, as Sweep lists them, and
refuses before anything is written. A place whose manifest cannot be read is not
counted, so its overlap is not checked: Sweep reports it failed, and one unreadable
file does not stop every Make. A place whose Make wrote no manifest yet is not
counted either.

A submodule's stashes land in the submodule's own repository on return, as
`workspace/<id>/stash/<n>` there, and the superproject gets no stash refs. The
return's note names the landed branch the apply command uses (`stash/0`, or
another name when that one was taken), and where the older stashes are.

The fake docker runs the mounts' arguments, not the mounts. CI runs rw mode's
docker tests (`docker_rw_test.go`) under runc; rw mode is not yet tested on
gVisor or Kata. `Status` runs the same script in the place at the
person's paths, which the fake cannot run.
