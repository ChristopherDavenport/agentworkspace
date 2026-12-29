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
const PlanOut = "{out}"

type DeriveRequest struct {
    Workdir  string            `json:"workdir,omitempty"` // as MakeRequest.Workdir; "" keeps the source's
    Limits   MakeLimits        `json:"limits"`            // zero fields keep the source's; never above them
    Network  *PlaceNetwork     `json:"network,omitempty"` // nil keeps the source's; never wider
    Labels   map[string]string `json:"labels,omitempty"`
    Group    *PlaceGroup       `json:"group,omitempty"`    // nil: in no group, whatever the source is in (docs/checkout.md, Groups)
    Baseline *Baseline         `json:"baseline,omitempty"` // nil: per-place caches start empty
}

// Baseline names the cache a derived place's per-place caches lie over.
type Baseline struct {
    Build []PlanCommand `json:"build"` // commands that fill the caches, run at the pin; no {out}
}

// PlanCommand is an argument list, never a shell line. Every path of a plan (a
// command's Dir, Restore, Remove) is relative to the location, the place's root.
type PlanCommand struct {
    Argv []string          `json:"argv"`
    Dir  string            `json:"dir,omitempty"` // relative to the location; "" is the location
    Env  map[string]string `json:"env,omitempty"` // values may hold {out}
}

type Plan struct {
    Baseline       *Baseline     `json:"baseline,omitempty"`
    Build          []PlanCommand `json:"build,omitempty"` // step one, in one container: may run project code (build scripts, macros)
    Run            []PlanCommand `json:"run"`             // step two: the tests, each command in a container of its own
    Restore        []string      `json:"restore,omitempty"` // paths laid over the tree from the pin
    Remove         []string      `json:"remove,omitempty"`  // paths removed from the tree
    TimeoutSeconds int           `json:"timeout_seconds,omitempty"`  // both steps together; zero is the maker's
    MaxOutputBytes int64         `json:"max_output_bytes,omitempty"` // each step's output, the commands' together; zero is the maker's
}

type RunResult struct {
    Build    StepResult `json:"build"`
    Run      StepResult `json:"run"`
    Restored []string   `json:"restored,omitempty"` // paths laid over, as found at the pin
    Removed  []string   `json:"removed,omitempty"`  // paths removed that were present
    Changed  []string   `json:"changed,omitempty"`  // paths that differ from the pin and were not restored
    Unsplit  bool       `json:"unsplit,omitempty"`  // the plan gave no Build, so nothing was split
    NoPin    bool       `json:"no_pin,omitempty"`   // the source has no pin of the person's: nothing was restored, no baseline
    Notes    []string   `json:"notes,omitempty"`
    Dir      string     `json:"dir,omitempty"`      // the host directory that keeps the run's output
}

type StepResult struct {
    Ran      bool            `json:"ran,omitempty"`
    Commands []CommandResult `json:"commands,omitempty"` // one for each command of the step, in order; Ran says which started
}

type CommandResult struct {
    Ran      bool   `json:"ran,omitempty"`      // the command started; false after an earlier stop or the build container's end
    Exit     int    `json:"exit"`               // docker's; meaningful only when Ran and neither TimedOut nor Overflow
    Output   string `json:"output,omitempty"`   // host path of this command's own output file, stdout and stderr in order
    Bytes    int64  `json:"bytes,omitempty"`
    Overflow bool   `json:"overflow,omitempty"` // the step's output bound was passed here; the command and the step were ended
    TimedOut bool   `json:"timed_out,omitempty"`
}

type Brought struct {
    Repos []BroughtRepo `json:"repos,omitempty"`
}

type BroughtRepo struct {
    Path string       `json:"path"` // the repository's path relative to the location, as Repo.Path
    Refs []BroughtRef `json:"refs,omitempty"`
}

type BroughtRef struct {
    Name string `json:"name"` // the ref written in the place, refs/heads/brought/<from>/<branch>
    OID  string `json:"oid"`  // the head's oid as the host listed it
}
```

`Restore` and `Remove` are path patterns, and the grammar has one owner:
`RestorePattern` in the root package (`ParseRestore`, `Matches`, `Anchor`), which
`Plan.Check`, `checkout` and any caller that guards writes use. A pattern is one of
five forms, every path relative to the location and slash-separated:

| Form | Matches |
| --- | --- |
| `a/b/c` | that path |
| `**/name` | a file called `name` at any depth, the top included |
| `**/glob` | a file whose base name matches the glob (`*`, `?`, `[...]` as `path.Match`) at any depth: `**/*_test.go`, `**/conftest.py` |
| `dir/**` | every file under the directory `dir` |
| `**/dir/**` | every file under a directory called `dir` (a name) at any depth: `**/testdata/**`; not `p/testdata` as a file, not `p/mytestdata/f` |

In a glob a character class negates with `^` (`[^a]`, as `path.Match` has it), not `!`
(`[!a]` is refused), and a brace is refused in every form (`**/*.{go,py}` would match
nothing under `path.Match`: give two patterns). A glob character anywhere else, `..`, an absolute path, an empty or `.` segment,
a NUL or a backslash, a `.git` element and `{out}` are refused, and a `.git`
path never matches. A malformed glob is a parse error wrapping `path.ErrBadPattern`.
`Plan.Check` and `DeriveRequest.Check` report every fault joined, as
`MakeRequest.Check` does.

In a plan's commands and environment, `{out}` is a directory the maker
gives the plan: writable in the build step, read-only in the run step.

Errors: `ErrNotDerivable`, wrapped with its reason (the source is in rw
mode, is not running, or was made before pins were
kept), `ErrNoPin` (a `Restore` or a baseline asked of a source with no
pin of the person's), `ErrTooManyPlaces`, `ErrWider` (a request asks
for more than the source has), and the existing sentinel errors of a
place that is gone or busy.

## The pin

Restoring a file "from the pin" needs the pin's content somewhere a
place cannot write. Today it is not: a clone-mode place starts from the
person's working tree (`StartTree`: HEAD, the tracked changes of
`stash create`, and the untracked files `Make` copies in), and the
objects of the untracked files exist only in the clone's own object
directory, which the place writes.

So `Make` keeps a pin for each repository, before the place starts:

- A bare repository `StateDir/<id>/pin/<clone>.git` with an empty
  template, whose alternates name the person's object directory. After
  the start trees are final (`refreshStartTrees`, so a clone that holds
  nested clones pins the tree its manifest records), `Make` writes a
  commit of `StartTree` in the clone (host git runs there before start,
  as now) and fetches it into the pin repository as `refs/pin/start`.
  A gitlink in the tree is fetched as the entry it is; a nested clone
  has a pin repository of its own, and a path inside it is read from
  that one. Only the host writes it afterwards, and it is
  removed with the place.
- The manifest gains `pin: true` for the repository. A place made
  before this is `ErrNotDerivable`.
- **A resumed place has no pin of the person's.** With `From`, the start
  is the tip of a branch an earlier agent wrote. Its pin repository is
  kept all the same, for `Changed` and for deriving, but the manifest
  marks it `pin_from: true`: a `Restore` or a baseline asked of it is
  `ErrNoPin`, since restoring from it would restore an agent's file and
  a baseline at it would run an agent's code over a cache others share.
  Carrying the original pin through a return is left for later.

`Restore`, `Changed` and the baseline read the pin repository, never the
clone and never by the start oid in the person's repository.

## The snapshot

For each repository of the source place, in manifest order:

1. **In the place** (`livePlace.Exec`, with the in-place git scripts of
   `pack.go` and the bundle stream of `return.go`):
   `GIT_INDEX_FILE=<tmp> git read-tree HEAD`, `git add -A` under that
   index, `git write-tree`, `git commit-tree <tree> -p HEAD` with the
   maker's identity and a fixed date, then `git bundle create - <ref> ^<start>`
   streamed out through the existing `bundleSink`, so `MaxBundle` holds.
   `<start>` is the repository's start oid from the manifest. git bundle
   takes no bare oid, so the bundle step holds the commit under a ref
   `refs/workspace-detached/snapshot-<random>` for the length of the
   call and removes it again, also when the step fails: no ref is left in
   the place. Its index, branch and stash are untouched; the temporary
   index is removed. A repository whose tree is the start tree is clean:
   it has no bundle, and the derived clone starts at a commit of the pin's
   tree on the start head.
2. **On the host:** the existing head listing and name checks
   (`listHeads`), then two repositories. A scratch quarantine as
   `lander.quarantine` makes one (bare, empty template, alternates on
   the person's object directory alone), into which the bundle is
   unbundled; then a fetch from it into the kept quarantine, with
   `fetch.fsckObjects` and `transfer.fsckObjects` on, as a return
   fetches into the person's repository. The new objects are checked as
   they cross and nothing walks the person's history. (A fetch straight
   from a bundle is not relied on to check objects.) `checkGitlinks`
   runs as it does for a return. The snapshot is held in the kept
   quarantine as `refs/derive/<n>`; the scratch one is removed.
3. The quarantine lives at `StateDir/<derived id>/quarantine/<clone>` and
   is removed with the derived place. Nothing that outlives the derived
   place leans on it (see its return, below). Nothing is written to the person's
   repository: no ref, no object.

The rule of `docs/checkout.md` holds as it stands: host git runs in the
person's repository (to read its object directory's path) and in a
directory only the host writes. It never runs in the source place's
clone, and the derived place never has the source place's objects as an
alternate.

A repository is clean when its tree is the pin's tree, not when it
matches HEAD. Nested clones and gitlinks are snapshotted as `TreeOfWith`
takes them for a return, and the in-place git runs with the settings
the return's pack uses.

A snapshot holds tracked changes and untracked files that are not
ignored. Ignored files are not in it. Files outside the repositories
(the outside overlay) are not carried.

## The derived place

`Derive` makes a place as `Make` does, with these differences:

- **Its clones** are made as `Make` makes a clone, but from the kept
  quarantine instead of the person's repository: the snapshot's objects
  are fetched from the quarantine into the clone, so the clone borrows
  the person's object directories alone (an alternate that names the
  quarantine would lead git in the place through the quarantine's own
  alternates, host paths the place does not have). The work tree is the
  snapshot's tree; HEAD is a branch `derived` at the snapshot. A
  snapshot with nothing to carry has no bundle, and the clone starts at a
  commit of the start tree, made on the host from the pin, with the start
  head as its parent. Either commit is recorded as the repository's
  `snapshot` in the manifest.
- **Its checkout runs none of the person's programs.** The tree is one
  an agent wrote, attributes file included, and host git keeps the
  person's global configuration, where filter drivers such as lfs are
  defined. So every host git call that writes or reads the derived work
  tree runs with no global and no system configuration
  (`GIT_CONFIG_GLOBAL` and `GIT_CONFIG_SYSTEM` at `/dev/null`), so a
  `filter=` attribute names a driver that does not exist and the
  content is written as it is stored. A file kept by lfs is therefore
  its pointer in a derived tree, and the result's notes say so when the
  tree's attributes name a filter. `Make`'s resume from a `From` branch checks an agent's tip out the
  same way (`Git.NoPersonConfig`), so a resumed place holds a filtered
  file as it is stored too.
- **Its pin** is the source's: the snapshot copies the source's pin
  repositories into the derive's temporary directory while it holds the
  source's turn, the derived place's are those copies, moved
  (`refs/pin/start`), and its manifest copies the source's start members
  and `pin_from`. `Restore` and a baseline read from it.
- **Its pins** in the person's repository are its own, as a made place's
  are: `refs/workspace-pin/<id>/<clone>/start` at the start head and
  `/stash` at the person's stash. `Derive` chooses the new place's id first
  and makes them under the source's turn, while the source's pins hold the
  same objects; every failure unpins, and the temporary directory records
  them so that a `Sweep` unpins for a process that died before the place's
  manifest. Its clone, its pin repository and the
  repositories that hold its work borrow what those keep, so they stay
  until the place is over.
- **Its mode** is clone. A source in rw mode is `ErrNotDerivable`. A
  derived place can be a source: its snapshot is the commit of its
  work on top of its own HEAD, so the next place has what it committed,
  what it did not, and the snapshot it began from.
- **Its image, runtime, user and ecosystems** are the source's. Limits
  and network are the source's or narrower (`ErrWider` otherwise): no
  limit above the source's, and a network whose hosts are a subset.
- **Shared caches** are mounted as `Make` mounts them: an overlay with a
  fresh upper layer over the host's directory, or a read-only bind. The
  source place's upper layer is not read.
- **Per-place caches** are an overlay with a fresh upper layer over the
  baseline's directory for that cache (below), or an empty directory
  when there is no baseline.
- **Its manifest** records `derived_from: <source id>`. That is where it
  came from and decides nothing about its life; the places derived from a
  place are found by reading the manifests.
- **Its return** (`Return`, `Abandon`) packs in the place as any
  place's does. On the host the bundle is checked through a scratch
  quarantine whose alternates name the person's objects and the kept
  snapshot quarantine (the bundle's prerequisite is the snapshot, which
  the person's repository does not hold), then fetched with object
  checks into `StateDir/<id>/returned/<clone>.git`, whose own alternates
  name the person's objects alone: the fetch therefore copies the
  snapshot's objects in with the work, and the returned repository
  needs nothing of the snapshot quarantine once it is made. No branch and
  no object is written to the person's repository. `Returned` reports
  each repository with `Held: true` and no landed `Branch`, and the
  manifest records each head as the host listed it (`returned`). The
  place's container, volumes, clones and kept quarantine are removed at
  the return; its directory, with `returned/`, `pin/` and the manifest,
  and its pins stay while work is held. A derived place is never
  persistent.
- **Its life** is its own. It ends with `Abandon`, `Drop`, `LandHeld`, a
  `Return` with nothing to hold, or a `Sweep` past `RestingMaxAge` of a
  place nobody holds, or a `Bring` of its work. Returning, abandoning or losing the source changes
  nothing about it (`docs/peer-place.md`).

The source place keeps running throughout. `Derive` takes the source's
turn (`takeTurn`) only for the snapshot, so a `Fetch` or a second
`Derive` waits for that and no longer. It reads nothing of the source
after that, so a source that ends right then does not fail it.

## Services

A derived place gets fresh instances of its source's services, on a network of its own, unless
`DeriveRequest.WithoutServices` is set; a plan run may name services (`Plan.Services`) and gets instances of its own for
the run step. Neither shares anything with the source's services. A run's services are fresh for each run and shared by
the commands of that run, so one command can leave state in a service that a later command of the same run sees.
`MaxHeld` counts within one maker process. A run holds a lock (`container.LockServices`) on its services' name until they
are removed, so the sweep of orphans never takes a live run's services. See `docs/services.md`.

## The baseline cache

A place can write its own per-place caches, so a derived place must not
start from them. It starts from a baseline: caches filled by commands
the caller names, run by the maker at the pin, in a place nothing else
writes.

- **Key.** The hash of: each repository's pin tree, the image digest,
  the runtime, the ecosystems, and the baseline's commands (argument
  list, directory, and environment sorted by name)
  and environment. It is held at `StateDir/baselines/<key>/`, with one
  directory for each per-place cache and a `done` file.
- **Built once.** The first `Derive` or `Run` that names a baseline with
  no `done` file builds it, under a lock on the key, so a second caller
  waits and then finds it. The maker checks the pin's tree out of the
  pin repository (with no configuration of the person's, as above) and
  runs the commands in a one-shot container over it, with no network
  and the baseline's cache directories read-write as its per-place
  caches, then removes the tree. A command that exits non-zero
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
container of its own. Nothing an agent wrote is in it, which is why a
source marked `pin_from` has none (`ErrNoPin`).

Lock order, everywhere: the run turn of a place (the turn that serialises
its `Run`s), then the place's own turn, then the state lock. A `Derive` takes
the source's turn for the snapshot and releases it; then the baseline's lock,
if one must be built; then the state lock for the count and the new place's
directory. A baseline is never built while a place's turn or the state lock
is held (a `Run` holds its run turn, which no other call needs), and at most
one baseline builds at a time in a maker. `Return`, `Abandon` and `Sweep` of a
place cancel this maker's runs on it, which a place's single holder makes all of
them, take its run turn and then its turn, so a run is gone before the place is,
and nothing a run does afterwards makes the place's directory again (`keepOut`
opens it, never makes it). No call holds the turns of two places; `Bring` takes
only the turn of the place it brings into, and the directory lock of the returned
place it reads.

## The tree's name

A run, a status read and a return all need one name for "the place's tree
now", and the place must not be able to bend it. `git add -A` in the place
reads the place's own `.git/info/exclude`, which `Clone` writes and the agent
can edit, so a line there hides a file. The maker therefore records, for each
repository, the exact text it left in that file before the place started
(`excludes` in the manifest, host side: the repository's and the person's
excludes, the mount points and the copied files), and names the tree by a
script (`name_tree`, in `NamedSnapshotScript`, `TreeScript` and the return's
`CommitScript`) that does not read the place's file or any global excludes: a
temporary index from HEAD, the tracked files as `git add -u` takes them (edits
and deletions), the untracked files that the tracked `.gitignore` files and the
recorded rules leave, then the gitlinks the place started with. The tree oid is
the name: committing without changing a file does not change it.

- **The rules** are passed to the script as an argument and given to
  `git ls-files` as `-x` patterns: git reads an exclude file by its size, which
  a pipe has none of, and a file the script made is one the place could race.
  Each line is read as git reads an exclude file (a trailing carriage return
  dropped, blank and `#` lines dropped, trailing spaces trimmed unless a
  backslash quotes them).
- **Precedence is intended.** A `-x` pattern ranks above the tracked
  `.gitignore` files', so a `!` there does not undo a recorded rule: a recorded
  rule is the maker's (a mount point, a copied file), not the project's. The
  person's own order is the other way round, and `StartTree` was computed with
  git's own precedence, so a repository whose `.gitignore` un-ignores one of the
  maker's lines has a start tree that holds the file and a name that does not:
  it never reads as unchanged. Tests pin both.
- **The place's `.git/config` does not bend it.** `.git` must be a directory (not
  a link or a file), `GIT_DIR` and `GIT_WORK_TREE` are set, which beat
  `core.worktree`, and `core.sparseCheckout`, `index.sparse`, `core.fileMode`,
  `core.symlinks`, `core.autocrlf`, `core.eol` and `core.safecrlf` are fixed by
  `-c`. The clean filters and attributes the repository's own files name stay in
  force (so does `.git/info/attributes`).
- **Scratch files.** The index and the list of untracked paths are in the place's
  `.git` and carry a suffix of sixteen hex digits the host chose for this call
  (`crypto/rand`); the script refuses a suffix of any other form or files already
  there, and removes its own in a trap. A naming that outlives its caller's
  timeout therefore cannot be under another call's files. A process in the place
  could still delete and recreate them around the snapshot; no more is done
  about that, since such a process could equally change the files the snapshot
  is reading. A killed script leaves files of its own suffix, which nothing reads.
- **Objects.** Naming writes loose objects for the changed and the untracked
  files into the place's object store, and nothing collects them. It writes no
  ref and leaves the place's index alone.
- **Bound on the rules.** The recorded text reaches the place as one argument, which
  a container caps at 128 KiB, so the maker records at most 64 KiB for a repository
  (`maxRecordedExcludes`). A repository with more records none: `Make` and `Derive`
  say in `Made.Notes` that it has no tree name, and it behaves as a place made before
  rules were recorded: `Tree` is `ErrNoTreeName` naming it (and fails whole when only
  one repository of several lacks rules), `Run` has no `Trees` and a note, and the
  return commits it by the place's own rules.
- An untracked nested repository is left out of the name; `git add -A` would
  take it as a gitlink, which an intake refuses as new.

The interfaces:

- `TreeNamer.Tree(from)` names the running place now, per repository, within
  `DockerOptions.TreeTimeout` (30 s; past it `ErrTreeTooLarge`, which is the time
  bound and not a size).
- `RunResult.Trees` is the tree the run was of, from the snapshot the run made
  (`Derive` snapshots use the same script).
- `ReturnedRepo.Tree` is the tree of the head the return carried, as the host
  lists it. It is empty for a repository with nothing to land. A clone-mode
  repository with recorded rules is committed at the return by the same script, so
  its tree is the name taken just before, with no write between. Two consequences:
  a file the agent hid through its own exclude file now comes back, and an agent
  that deletes the maker's lines from that file no longer carries mount points or
  copied files back. A repository in rw mode, and a linked worktree, keep the
  place's own rules (an rw place has no recorded rules). `Tree` describes the main
  head alone: `ReturnedRepo.Unnamed` lists the other refs the return carried, landed
  or held, such as a branch committed in a linked worktree, which `Tree` does not
  cover.
- A place made before the rules were recorded has no name: `Tree` is
  `ErrNoTreeName`, and `Run` works as before with no `Trees` and a note; its return
  commits by the place's own rules.

## Running a plan

`Run` starts no long-lived container. It derives a tree and runs
one-shot containers over it (`container.Run`, as a return's rerun
does), in the source's image, user, runtime and limits, with no
network whatever the source's is.

1. Checks the plan, snapshots `from` (under its turn), builds the
   baseline if it must, counts against the cap, and makes the derived
   clones.
2. **Lays the tree out**, on the host, in the derived clones: removes
   every path matching `Remove` (a literal one is looked up through
   links in the tree, and one that leads out of the repository ends the
   run), then for every path matching `Restore`
   in the pin's tree writes the pin's content over it, read from the
   pin repository. A path whose parent in the tree is a symbolic link
   has that link replaced by a directory first. Writes go through an
   `os.Root` on the clone, as `Fetch`'s do. `Changed` is every path
   whose content differs from the pin's and matched no `Restore`
   pattern, from a tree diff in the kept quarantine against the pin.
3. **Build step:** one container runs `plan.Build` in order, each
   command with its own directory and environment, by an exec in it,
   stopping at the first non-zero exit. It has the derived
   tree read-write, `{out}` read-write, shared caches as a place has
   them, and each per-place cache as a fresh overlay over the baseline.
   Output goes to a file.
   **Then the tree is held to the plan again**, on the host, once the
   build container is gone and before the run step or its services
   start, since a build may run project code. A file or link at a
   literal path of `Remove` is taken out; a directory there stays. The
   path is looked up as a program would, through links in the tree, and
   one that leads out of the repository ends the run. The other
   patterns say only what the build starts without, since installs and
   builds write there. Then each restored file is written again if it
   differs from the pin's: missing, another kind, another executable
   bit, other content, or under anything but real directories (a link to
   the same content differs). A file that does not differ is not
   touched, so cargo and others do not take it for changed. A note gives
   how many paths that was and the first five. A path that cannot be put
   back ends the run with an error that names it. This counts against
   the plan's time.
4. **Run step:** each command of `plan.Run` runs in a container of its
   own, whatever the others exited with. It has the tree as a private
   overlay over the built tree (it may write; what it writes is its
   own and is thrown away; the overlay is made without `metacopy`,
   since its lower layer is a tree a container wrote), `{out}` read-only, shared caches as a place
   has them with a fresh upper layer, and each per-place cache as a
   fresh empty directory. The build step's cache overlay is not
   mounted. Each command's output goes to a file of its own.
   In both steps a shared cache also has, above the host's directory,
   what was fetched into the source before the run's snapshot
   (`docs/checkout.md`, Fetch), so a package the host lacks resolves
   offline. What the source itself wrote into a cache is never seen, and
   a derived place gets the same layer, as `Derive` takes it.
   A command of either step runs as `container.JoinOutput` has it, so
   its standard output and standard error are one pipe inside the
   container and the file holds them in the order written. A program
   whose name begins with `-` is the exception: it runs unjoined.
5. Removes the derived clones, overlays and quarantine, and keeps the
   output files at `StateDir/<from>/runs/<n>/`, which live as long as
   the source place. What a container wrote may not be the host user's
   to remove, so the removal runs in a one-shot container where the
   host's fails, as a rerun's does, and `Sweep` does the same.

Every one-shot container mounts the person's object directories and the
kept quarantine read-only at the slots the derived clone's alternates
name, as a place's container does, so git works in it. The upper layer
of each overlay and `{out}` are bounded in size by the maker
(`DockerOptions`), and a step that passes the bound fails as one that
passes `MaxOutputBytes` does.

The run step runs even when the build step failed, since a build that
fails for one package is the ordinary case and the commands decide what
to do with what was built. A step whose output passes `MaxOutputBytes`, or
the plan's `TimeoutSeconds`, is ended and marked. With no `Build`, the run step
is the whole plan, over the laid-out tree, and `Unsplit` is set.

`Run` returns exit statuses and paths. It parses nothing: reading the
output is the caller's.

As built (`checkout/plan.go`, `checkout/planrun.go`):

- `from` is a running clone-mode place, as for `Derive`, except that it may itself
  be derived: a peer checks its own work. The run is snapshotted from the derived
  place's state, `Restore` reads the person's pin (a derived place carries its
  source's), and the run place is a throwaway marked `run`, never listed as derived
  from the place and never a source. Runs on one place go one at a time, by
  a turn of their own, so the snapshot's short turn on the place is all a run holds
  of it, and a baseline is built with neither held.
- The run has a state directory of its own, locked for its life, counted against
  the cap and marked `run` in its manifest, so `Sweep` removes one nobody holds. The
  output is kept in the place's `runs/<n>/`, which `Return`, `Abandon` and the end
  of the place remove: `build-<n>.out` and `run-<n>.out`, one file for each command, and `out/`, the regular files the plan left in `{out}`, within
  `MaxPlanOutput` in all. `RunResult.Dir` names that directory. The root `Plan` has
  no list of files to keep, so `{out}` is what is kept; a file that is not regular
  or would pass the bound is named in `Notes` and left behind.
- `TimeoutSeconds` and `MaxOutputBytes` may not pass the maker's
  (`DockerOptions.PlanTimeout`, default 30 minutes, and `MaxPlanOutput`); zero is
  the maker's. The output bound is one for each step, not for each command. A step
  that passes it is ended and marked `Overflow`; a timeout is marked `TimedOut`
  and is not an exit status, and a run command it ended has none. When the build
  step spends the plan's time, the run step does not run, and a note says so.
- `Changed` is what differs from the pin and was not restored: a file that matches a
  `Restore` pattern but that the pin does not hold (a new test file) is kept as the
  place has it, and is listed.
- `PinReader.PinHas(from, paths)` tells, from the pin repositories on the host and
  with no container, whether each location-relative path is a file in the pin of a
  running place (at most 1000 a call; a path in a nested repository is read from its
  own pin; a directory, a repository and an absent path are false; a place with no pin
  of the person's is `ErrNoPin`). `DockerMaker.KeptRuns()` is the number of runs whose
  output a place keeps (`DockerOptions.MaxKeptRuns` with its default).
- Statuses. A run command has a container of its own, and the build step's
  commands are execs in the step's one container: each command's exit status is
  the one docker reports, never a file a container wrote. (A baseline's build
  runs its commands from one script in one container and records the statuses in
  a file that script writes: they are the build's own claim, and a command in that
  container can write them too. The host reads that file through an `os.Root`,
  without following a link or blocking, takes a regular file of at most 4 KiB of
  integers, and records anything else as unknown.)
- The build step is one trust unit. Its commands are execs in one container, so a
  command that leaves a background process can change the tree and the caches
  that later build commands see (it cannot change their output files, which the
  host writes, or their exit statuses, which are docker's), and every process dies
  with the container when the step ends, before the run step. A command that
  kills the container's first process ends the step: the commands after it have
  `Ran` unset and a note says the build container ended, which the maker tells
  from a docker failure by inspecting the container.
- The output of a run is kept in the place's `runs/<n>/`, which grows for the life
  of the place unless bounded: `DockerOptions.MaxKeptRuns` (default 8) keeps the
  newest runs of a place and removes the older directories, through an `os.Root`,
  when a run finishes keeping its output.
- Not built: a bound on the disk an overlay's upper layer or `{out}` may use.
  Docker's local overlay volumes take none, and the note states none. What
  `MaxPlanOutput` bounds is the output kept, not what a command writes while it
  runs: one run can fill the state disk.

What this gives: the build step may run project code (Rust's
`build.rs` and procedural macros, Node's build scripts), with no
network, as one trust unit with the tree and the caches writable. When
the run step starts, the files `Restore` named are the person's, and no
file or link is at a literal path of `Remove`, unless `Restore` writes
it or a link in the tree leads from there to a restored file. This also
holds when the build failed. It does not give more:

- The other `Remove` patterns say nothing once the build has run.
- A new file that matches a `Restore` pattern and that the pin does not
  hold stays.
- The build can write the location outside every repository, and each
  clone's `.git`. Both stay as it left them.
- Everything else, installed dependencies and build output included, is
  what the build left, so a hostile build can still forge a pass.

In the run step each command sees the tree and `{out}` as they were
when it started and can change neither for another command, nor any
cache a build reads. A caller chooses the grain: one command for all
the tests costs one container start and lets one test disturb another;
a command for each package costs a start each (about half a second on
runc) and does not.

## Bringing work in

`Bring(into, from)` gives a running place the work a derived place
returned:

1. `from` must be a returned derived place whose repositories are held,
   and `into` a running clone-mode place that holds the same
   repositories (by path). An `into` in rw mode is refused: its `.git`
   is over the person's tree.
2. For each repository, the host makes a bundle from the returned
   repository of every returned head against the `into` place's start
   oid, which the place holds through its alternates. (The bundle the
   place packed has the snapshot as its prerequisite, an object no ref
   of the place keeps.)
3. The host writes it into the `into` place's clone under
   `.git/workspace-in/`, through an `os.Root` on the clone, as a new
   file of a random name created exclusively and without blocking, so a
   link, a FIFO or a file put there beforehand is refused, not
   followed.
4. In the place, `git fetch <bundle> 'refs/returned/heads/<name>:refs/heads/brought/<from>/<name>'`
   (one refspec for each head, which the host built from the bundle's own
   listing; a detached head is `detached/<n>`) runs with the in-place git, and the
   file is removed. No refspec is forced.
5. Each branch is read back from the place; when every one is at its oid,
   `from` is over and its held repositories are removed (`docs/peer-place.md`).
6. `Brought` lists the branches, with the oids of the bundle's heads as the
   host listed them. Merging is the agent's, with git in its place.

The objects were checked on the host when `from` returned, so what
enters is a file the host made from objects it checked. Host git does not run
in the `into` clone. `into` may be any running clone-mode place with the
repositories, another derived place included, and it does not matter what became
of the place `from` was derived from.

Held work also reaches the person's repository without a place to bring it
into: `LandHeld` (`docs/peer-place.md`).

## The cap

`DockerOptions.MaxPlaces` bounds the places a maker holds at once:
made, derived, and one for each `Run` in progress. Zero is the default
of 8. `Make`, `Derive` and `Run` past it return `ErrTooManyPlaces`, whose
message suggests a `Sweep`. The count is taken under the state
directory's lock (`lockStateWait`), which every process of the maker
shares, from the manifests, and takes no lock on another place's
directory: a place counts when it is not ended and records a container (so
a persistent place whose process has exited counts, and so does a `Make`
or a `Derive` that crashed early, since the container's name is recorded
before the container exists), and so does each run directory, whichever
process made it. A crashed place or run therefore holds its slot until a
`Sweep` removes it. A returned derived place that holds work has no
container and does not count. A baseline build is not counted and is taken
before the count, so runs waiting on one baseline cannot hold every slot it
needs.

## After a crash

`Sweep` already unmakes a place whose `Make` did not finish. It also
removes: a `Run`'s clones,
overlays and quarantine whose lock nobody holds (a `Run` holds its
directory's lock for its whole life, so a dead one does not count
against the cap); a scratch quarantine; and a baseline directory with
no `done` file whose lock nobody holds.

## The manifest

New members, each absent on a place made before: for a repository
`pin`, `pin_from`, `snapshot` (the commit a derived clone began at); for a place `derived_from`,
`baseline_key`, `returned` (a derived place's returned heads), `held_since`, and
`runs` (count). A `derived` member an earlier version wrote is ignored.

## Where the code goes

| File | Holds |
| --- | --- |
| `maker.go` | the three interfaces, the types, their `Check`s, the errors |
| `checkout/snapshot.go` | the in-place snapshot and its bundle |
| `checkout/pin.go` | the pin repository at `Make`, reading a path and a tree diff from it |
| `checkout/quarantine.go` | a kept quarantine filled by a checked fetch from a scratch one, with host-only alternates; `lander.quarantine` stays for landing |
| `checkout/derive.go` | `DockerMaker.Derive`, the derived manifest, narrowing checks |
| `checkout/baseline.go` | the key, the lock, the build, the sweep |
| `checkout/plan.go` | `DockerMaker.Run`, the tree layout, the one-shot containers of both steps, output files |
| `checkout/bring.go` | `DockerMaker.Bring`, and a derived place's return into state |
| `checkout/held.go` | `DockerMaker.LandHeld` |
| `checkout/docker.go`, `place.go`, `manifest.go` | the cap, `derived_from` and sweep rules |
| `docs/checkout.md` | a section pointing here, and the manifest's new members |

## Tests

As `Make` and `Return` are tested: with the fake `Docker` and real git
under `t.TempDir()` for every step that needs no container, and with
`//go:build docker` tests for the whole path.

Without docker:
- a snapshot holds a committed change, an uncommitted change and an
  untracked file, and leaves the source's index, branch and status as
  they were;
- the pin repository holds the person's uncommitted and untracked start
  content, `Restore` of such a file gives the person's version, and a
  place resumed with `From` answers `ErrNoPin`;
- a derived checkout of a tree whose attributes name a filter the
  person's global configuration defines runs no filter (a driver that
  writes a marker file proves it);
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
  unmade, and a dead `Run`'s directory does not count;
- a returned derived place writes nothing to the person's repository but
  its pins;
  `Bring` writes only under `brought/<from>/`, works after
  the source place has pruned unreferenced objects, and refuses a FIFO,
  a link and an existing file at its target.

With docker:
- `Run` over a Go module: a change in the source place is in the run,
  a file restored from the pin is the pin's, a cache entry planted in
  the source place's build cache is not used, a cache entry written
  by the run step is gone from the next `Run`, and a run command that
  overwrites a file in the tree or in `{out}` does not change what the
  next run command sees;
- a step that passes `MaxOutputBytes`, and one that passes `TimeoutSeconds`, ends
  and is marked;
- the source place is unchanged and still running afterwards;
- `Derive`, work in the derived place, `Return`, `Bring`, and a merge
  in the source place;
- a place derived from a derived one holds its work, and goes on when
  the one between has ended.

## What was measured

On the layout above, by hand, before any of it was written (docker, 4
CPUs, no network, a Go module of three packages): snapshot 0.03 s;
bundle, quarantine and checked fetch 0.1 s; clone 0.06 s; baseline
20 s, once; build step 3.0 s; run step 1.0 s; one `Run` end to end
about 4.8 s. The docker tests here are to show the same shape, not the
numbers.

## Not in this stage

- A source in rw mode.
- A pin of the person's for a place resumed with `From`.
- Carrying ignored files into a derived place.
- Services beside a derived place (stage 5).
- What a plan's commands are and what their output means (stage 3,
  `agentecosystem`).
- Serving these operations from workspace-mcp, which follows this
  release.
