# Changelog

All user-visible changes to this library. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/); before v1.0.0 minor
versions may break the API.

## v0.0.35 - 2026-12-30

- Added: groups. `MakeRequest.Group` and `DeriveRequest.Group` (`PlaceGroup`: a group's name and the place's own in it) put
  places of one `checkout.DockerMaker` on a network they share, where each reaches the others at `<member>.internal` on any port, and
  neither this machine, the home network, another group nor the internet. What each member has besides (egress,
  services) stays its own. `DockerOptions.Groups` allows it, off by default. Clone mode and the runtime runc only.
  The network goes with its last member, and `Sweep` removes what a killed maker left. A member of network none
  reports the mode `internal`. In `container`: `Config.Group`, `Group`, `GroupNetworkName`, `GroupDomain`,
  `LeaveGroup` and `SweepGroups`; `Container.Stop` takes a member out of its group. See "Groups" in `docs/checkout.md`.
- Security: a fetch refuses a string of `fetch.Refusal.Contains` also where the file spells it with escapes, as
  `"config\u0044ependencies"` in a `pnpm-workspace.yaml` or a `package.json` does. Such a file passed, and pnpm 10
  downloaded the package it named, though the ecosystem refuses `configDependencies`.
- Security: a made-up ref can no longer have `EndRef` end a process that no workspace started, this program's harness
  and shell among them. All that `Local`'s ref said can be read of any process of the machine, and a ref is kept in a
  record that others may have written. A process `Local` starts on Linux now has a random mark in its environment, in the
  variable `AGENTWORKSPACE_PROCESS`, and its ref carries it: a process whose environment does not show the ref's mark is
  not signalled, nor is a descendant that left the group. So a program that clears its environment, or writes its title
  over it (postgres, nginx, sshd), is never ended by its ref; what `EndRef` answers says that it may still run. A ref made
  before this has no mark and ends nothing. The mark is believed wherever it came from: whoever sets the environment a
  program starts with, as a project's `.envrc` does, can plant one there.
- Fixed: the end of a process never signals this program, an ancestor of it, or a group one of them is in. `EndRef`
  refuses a ref of them, and signals no member of this program's own group, which it counts among those that run
  on. A descendant of a process `Local` started that joined such a group is ended as before, by its own ID alone.
- Changed: `EndRef` ends nothing while the program that started the process runs, this one included, and says so. A
  session resumed or forked beside the one that still runs could have ended the other's processes.
- Changed: `Process.Close` counts the moment it gives a process to leave at the end of its input, two seconds, from when
  the input was first closed. A server or watcher whose input was closed as it started is sent SIGINT at once, where
  every `Close` of one waited two seconds first. An input that `Close` itself closes has the two seconds as before, and
  SIGINT and SIGTERM keep theirs. What is lost: a filter whose input was closed two seconds or more before the `Close`,
  and which is still at work on it, had two more seconds to finish and now has a SIGINT; `Wait` for it before `Close`. The
  same for a process in a container of its own, and for one behind `remote`, `mcpworkspace` and `tunnel`.
- Security: a clone-mode place holds the history of the commit it starts at and the start tree, and nothing else of the
  repository's objects. Its clone borrowed the whole object store read-only, so `git cat-file --batch-all-objects` in the
  place read other branches, dropped commits, stashes and files staged once. The same holds for a derived place and a
  run. The clone has a pack of its own now: about 1 to 3 seconds and the size of that history for each repository
  (4 to 6 MB for one of 3,000 commits, 140 MB for one of 146,000 objects). An rw place still mounts the object
  directories, since its working tree is yours.
- Security: `Derive`, and the `Return` of a derived place, refuse work that names an object which neither the work nor
  the history the place started from holds. An agent that knew the ID of such a commit could make it a parent, and the
  host, whose repositories borrow yours, put its history in the next place.
- Changed: a branch, remote branch or tag whose commit the start's history does not hold is not in the place. So where
  `origin/main` is ahead of the start, `git diff origin/main` and a rebase onto it do not work there any more: update
  your branch first, or start from one that has it. `Made.Notes` names the first few left out of each repository, and
  `ManifestRepo` has them all as `RefsLeftOut` (`refs_left_out`). A repository
  that has such a ref to a missing commit can be cloned now.
- Changed: `Clone` refuses a partial repository, as `Walk` does, takes no `ObjectSlots`, and a clone-mode or derived place has no mounts under `ObjectsMount`. This
  breaks the Go API.
- Fixed: the pins of a place that ended with work kept (`refs/workspace-pin/<id>/`) stayed in your repository for good.
  The kept bundle needs them, so they stay while it does: fetch what you want of it, remove the place's directory, and
  the next `Sweep` that can read the repository removes them. That holds too for a place kept by an earlier version, once a `Sweep` has seen it.
- Fixed: after a kill during a baseline's build (a check's first run), `Sweep` failed on a directory of root's under
  `baselines/<key>/overlays` ("operation not permitted") until the same check ran again, and left the build's container
  running and its volume. It removes all three now. What an earlier version's killed build left goes too where root
  wrote nothing in it, except its container and volume, which nothing names.
- Fixed: a `Derive` from a place of an earlier version works though a branch it started with was since deleted and
  pruned in your repository.
- Removed: `WithHostObjects`: a clone needs no objects of the host. This breaks the Go API.

## v0.0.34 - 2026-12-29

- Fixed: in a place made without an ecosystem, as over a repository that none is detected in, `ExecArgv` ran its command
  with the fixed PATH (`/usr/local/sbin:...:/bin`), and so did a plan's baseline build, so a program the image keeps
  elsewhere (`/usr/local/go/bin/go`, cargo) was not found. The image's PATH is now read for every place, as rw mode
  read it. A persistent place made before this keeps the fixed PATH until it is made again.

## v0.0.33 - 2026-12-28

- Added: `FollowsDir(fsys, name)` and the interface `DirFollower`, which `Local`'s `FS` is: whether a walk may enter a
  symbolic link as a directory. It may enter a link of the workspace proper that leads into a `WithFollowLinks`
  directory, and none past it, so a walk that asks this needs no guard against cycles.
- Changed: `WithReadRoots` takes a directory that `WithFollowLinks` names, one above it or one inside it, which
  `NewLocal` refused. By its own path a file there is read and never written; by the name of a link in the workspace it
  is written as before.

## v0.0.32 - 2026-12-25

- Removed: from `ecosystem`, `FromConfig`, `Config`, `FetchConfig`, `BackConfig`, `RefuseConfig`, `Step`,
  `ParseConfig`, `Shipped`, `Defaults`, `Detect` and `ecosystems.json`. They are in
  `github.com/ChristopherDavenport/agentecosystem`, where `Detect` also looks below the project's root and takes the
  ecosystems to ask. `ecosystem` keeps the contract: `Ecosystem` and its types, `Member`, `ResolveCacheDir` and
  `ExpandHome`. This breaks the Go API.
- Removed: `ecosystem.ObservedWarm` and `ecosystem.MemberNotes`, which nothing used. This breaks the Go API.
- Removed: the package `ecosystemtest`. It is `github.com/ChristopherDavenport/agentecosystem/ecosystemtest`. This
  breaks the Go API.
- Removed: `container`'s docker test `TestDockerEcosystem`. agentecosystem has it, and its variables
  `AGENTWORKSPACE_ECOSYSTEM_IMAGE` and `AGENTWORKSPACE_ECOSYSTEM_RUNTIME` are `AGENTECOSYSTEM_IMAGE` and
  `AGENTECOSYSTEM_RUNTIME` there.
- Changed: a cache's command gets no language's variables of its own accord. `ecosystem.Cache` has `DirEnv`
  (`dir_env`), the variables to set for it, and `DirPass` (`dir_pass`), the host variables it may see. It runs with
  HOME, the filtered PATH, `DirEnv`, and of the host's variables the cache's `Env`, those `DirPass` names,
  `XDG_CACHE_HOME` and `XDG_DATA_HOME`. `GOTOOLCHAIN`, `GOWORK`, `GOFLAGS`, `COREPACK_*` and `npm_config_offline`
  are no longer set, and `GOPATH`, `GOMODCACHE`, `CARGO_HOME`, `UV_CACHE_DIR`, `npm_config_cache` and `PNPM_HOME` are
  no longer passed. An implementation of your own whose cache is a command must supply those it needs, or a host with
  its own `GOPATH`, say, gives another cache.
- Changed: `ecosystem.Ecosystem` has the method `Dirs`, the directory names the language's tools fill, and
  `fetch.DefaultNever` and `fetch.DefaultOnlyTracked` are removed. A fetch now skips only `.git` unless
  `fetch.Options` names more. The docker maker passes it the names of all its ecosystems, and `NewDocker` refuses a
  name that is not one path element. A maker that holds only some ecosystems skips only the names those give. This
  breaks the Go API: agentecosystem v0.0.8 and earlier do not compile against this version.

## v0.0.31 - 2026-12-25

- Fixed: a pnpm fetch could be made by the project's own files to run code the image did not choose.
  - A dependency's build scripts ran in `pnpm fetch`: on pnpm 11 and 12, which read no `npm_config_*` variable, under
    `allowBuilds` or `dangerouslyAllowAllBuilds` in `pnpm-workspace.yaml`, and on pnpm 10 when that file also said
    `ignoreScripts: false`. `pnpm fetch` now takes `--ignore-scripts`, as the other commands do, and every setting of
    the pnpm ecosystem is given as `pnpm_config_*` too.
  - On pnpm 10 and later, `packageManager` (on 11 and 12, `devEngines.packageManager` too) had pnpm download that
    version and run it. Every command of the fetch and after it now takes
    `--config.manage-package-manager-versions=false` and `--config.pm-on-fail=ignore`, and the pnpm and npm fetches set
    `COREPACK_ENABLE_PROJECT_SPEC=0`.
  - A fetch now refuses a `pnpm-workspace.yaml` or `package.json` that holds `globalPnpmfile`, with a clear message,
    beside `pnpmfile`.

  On pnpm 12 a fetch of a project with a build script it does not allow no longer fails with `ERR_PNPM_IGNORED_BUILDS`.
- Fixed: an offline `pnpm install` in a place that has to resolve a version no longer fails with
  `ERR_PNPM_NO_OFFLINE_META` (#81). The pnpm ecosystem has a second cache, `metadata`, pnpm's whole cache directory,
  shared and an overlay as the store is; a fetch brings the metadata it resolved into the place, over older copies. A
  fetch into a place made before this release brings the rest as before and notes that it brought none of this cache. With pnpm 11
  and later the place does not find the shared store and metadata, so the offline install after a fetch cannot succeed
  there yet.
- Fixed: a package fetched into a place now reaches that place's plan runs and the places derived from it (#80).
  `checkout` keeps what each fetch brought into a shared cache under the place's state directory, never what the place
  wrote, and lays it over the host's. The disk holds that second copy, bounded for each fetch as the fetch is.
  `CheckOverlayPath` now refuses a backslash too.
- Changed: `Plan.Build` may run project code (#82). After it, `checkout`'s `Run` writes a restored file that differs
  again, and takes out a file or link at a literal path of `Remove`, with a note; the other `Remove` patterns say
  nothing then. A literal path of `Remove` is looked up through links in the tree, before the build too, and one that
  leads out of its repository ends the run. The rest is as the build left it, so a hostile build can still forge a pass.
- Fixed: a `container.Starter`'s `Exec` with a `Stream`, both steps of a `checkout` plan, and a baseline's build give
  standard output and standard error in the order written, not as docker's two pipes happen to deliver them, which could split a line (#79).
  The command runs behind `/bin/sh` (`container.JoinOutput`, added): it has `PWD` set, a program that cannot run is
  reported in the shell's words with status 127 or 126. A plan's build command is now looked up by that shell, and one
  that is a script with no `#!` line runs, as in the run step. In an image with no `/bin/sh`, a starter runs the command as before.
- Added: `workspacetest`'s Exec table checks that a `Stream` keeps the written order; `Backend.Unordered` and
  `ExecBackend.Unordered` skip it, with a reason, for a backend that cannot.

## v0.0.30 - 2026-12-24

- Changed: go in a place runs on the Go version the project names (`GOTOOLCHAIN=auto`, not `local`) when the shared
  module cache holds it, offline as before. The go ecosystem no longer sets `GOSUMDB=off`, with which go refuses even a
  cached toolchain; `GONOSUMDB=*` keeps modules from asking the checksum database. `GOPATH` is in the place's home, where
  go keeps what it checked a toolchain against, and not where the image had it. A `toolchain` line newer than the
  image's Go, which was passed over, now fails where the cache lacks that toolchain; `GOTOOLCHAIN=local` on the command
  goes on without it.

## v0.0.29 - 2026-12-24

- Added: `checkout.DockerOptions.LooksSecret` says which of a repository's ignored files and directories stay out of a
  clone-mode place, each with a note. Unset, all go in, as before.

## v0.0.28 - 2026-12-23

- Changed: `DockerMaker.Reopen` opens a derived place left working by a process that died, with no `Sweep` first: it rests it,
  then reopens it. A place a process holds is `ErrNotResting` as before.
- Fixed: `DockerMaker.Sweep` ends the services of a derived place it puts to rest, as `Rest` does, and reports one whose
  container it cannot stop as failed rather than recording it stopped.

## v0.0.27 - 2026-12-23

- Changed: a derived place depends on the place it was derived from for its snapshot alone. It has pins of its own in the
  person's repository (`Derive` now writes `refs/workspace-pin/<id>/` there), a derived place can be a source, and
  however its source ends it works, rests, reopens and holds its work as before. `DerivedFrom` is a record.
- Changed: `DockerMaker.Return` and `Abandon` end no other place. `Rest`, `Reopen` and `Drop` ask nothing of the source.
- Changed: `DockerMaker.Sweep` never drops held work. It keeps it, and lands it once it is older than
  `DockerOptions.RestingMaxAge` (action "returned"; "kept" with `Swept.Err` when the landing fails). `Manifest.HeldSince`
  records when the holding began.
- Changed (breaking): `Bring` and `BringAs` write branches, `refs/heads/brought/<as>/<branch>` (they wrote
  `refs/remotes/derived/<as>/<branch>`), so the place's own return carries what it did not merge; a branch already there
  that the work does not contain is never moved, and the bring fails. A return leaves out a `brought/` branch another
  head it carries contains.
- Changed (breaking): a place ends as soon as its work is brought. A second bring of it, like every call on it, is
  `ErrPlaceGone`, saying when and where the work went.
- Changed (breaking): a place v0.0.26 brought, whose held repositories are still there, is held work again, since its
  bring wrote refs no return carries: it can be brought again, and a sweep lands it. Where that work had been merged, the
  landed `workspace/<id>/` branch is a duplicate. One whose held files were freed is removed.
- Changed (breaking): `DockerMaker.Sweep` returns a derived place that rested past `DockerOptions.RestingMaxAge`, where it
  abandoned it, and the next sweep lands the work it then holds. A resting place's work reaches a branch in two sweeps.
- Changed: `DockerMaker.Sweep` pins, in the person's repository, a derived place an earlier version made, while the
  objects it borrows are there; what it cannot pin is named in `Swept.Why`.
- Changed: `PeerPlaces.Derived` reads the places derived from a place out of their manifests, in the order of their ids,
  for an ended source too. A tombstone an earlier version wrote (`parent-*`) reads as `ErrPlaceGone` with its reason.
- Changed: `DockerMaker.Drop` ends the place's runs first, and answers `ErrPlaceGone` for a place that is over before it
  touches anything. `Drop` and `Abandon` keep the bundle or clone of a repository a return refused, and `Abandon` of a
  place that is over is as of a plain one. A derived place that returns with nothing to hold leaves a tombstone
  (`DerivedChild.Reason` "returned").
- Added: `Dropped.Notes`, which names the bundle or clone a drop kept. The notes of `Abandon` and `LandHeld` and the
  `Why` of a sweep name them too.
- Added: `checkout.ManifestRepo.LeftOut`; a `BringAs` whose branch names a return would not carry is refused.
- Added: `checkout.ManifestRepo.LandErr`, a landing of held work refused for good, which is not tried again.
- Added: `HeldLander` and `DockerMaker.LandHeld`, which land a returned derived place's held work on
  `workspace/<id>/<branch>` in the person's repository, as a return does. The branch holds the snapshot commit the place
  began from.
- Removed (breaking): with the repeated bring, `Brought.Missing`, `Brought.Rewritten`, `StateBrought`,
  `DerivedChild.Refetchable`, `DockerOptions.MaxBroughtKept`, `checkout.Manifest.Freed` and
  `checkout.BringCheckScript`.
- Removed (breaking): `ErrDerivedDerives`, `ErrParentEnded`, `ParentEndedError`, `Returned.Derived` and `checkout.Manifest.Derived`
  (a manifest that has the member is still read).

## v0.0.26 - 2026-12-19

- Fixed: a plan's baseline build ran its commands with the fixed PATH (`/usr/local/sbin:...:/bin`), so a program an
  image installs elsewhere (`/usr/local/go/bin`, `/usr/local/cargo/bin`) exited 127 there while the run steps found it.
  The commands now run with the PATH a run step has: the maker's `Env` PATH when it names one, else the image's. The PATH
  is part of the baseline's key, so a baseline built before is not taken for this one and is built again.
- Fixed: a return of a place with nothing new left `ReturnedRepo.Tree` empty, so a check that ran on that very tree could
  not be matched to it. The commit step now reports the tree it computed for a clean main worktree under the recorded
  ignore rules (a `tree` line, kept in the manifest as `clean_tree`), and a clone-mode place that was not derived, with no
  ref moved and nothing landed or held, names it: the start tree, a place that began with uncommitted changes included,
  or the head's tree when the files were brought back to it. An rw place, a derived place and a place whose commit step
  ran before the tree was recorded still name none.

## v0.0.25 - 2026-12-19

- Fixed: a plan `Run` over a derived place was refused with `ErrNotDerivable` ("itself derived"), so a peer could not
  check its own work. It now runs as over a made place, restoring the person's tests from the pin the derived place
  carries. A derived place still derives nothing (`ErrDerivedDerives`), and a run place is listed under no place.

## v0.0.24 - 2026-12-19

- Added: `Place.ProjectText` (`ProjectText`: `Source`, `Path`, `Text`, `Clipped`), text a project wrote for whoever works in it, declared, bounded by `MaxProjectTexts`, `MaxProjectTextBytes` and `MaxProjectTextTotal`. `Validate` checks it, `Made` drops it, and `MergePlace` keeps made's and other's valid items, made's first, trimmed to the bounds.

- Added: `ServiceError` (`Kind`, `Service`, `Image`, `State`, `Output`, `Err`) with the kinds `ServiceImageNotListed`,
  `ServiceImageMissing`, `ServiceNotReady`, `ServiceTooMany` and `ServiceUnknown`, and `ServiceErrors`, so a consumer tells a
  service failure apart without matching text. `ValidateServices`, `Make`, `Derive`, `Reopen`, `Run` and `RestartService`
  return them; the text of each error is unchanged.

- Changed: a service restart starts the service empty: `ServiceEnv.Restart` and `RestartService` remove the service's
  container and the volumes only it mounts and make them again from the recorded image id, since docker drops a memory-backed
  volume's contents when its last container stops. `ServiceEnv.Reset` and `ServiceRunner.ResetService` are removed (they
  were never released). `container.MaxServiceReadyWithin` (5 minutes) bounds `ReadyWithin`; a place name holding `-svc-` or
  `-vol-`, or ending in `-svc`, a service network that is not internal with IPv6 off, and a volume target or name a spec
  cannot make safely are refused; a service container or volume is found by its owner and place labels as well as its
  name; bidirectional controls in a service's output are replaced; a vanished container reads as failed with the health
  note `container is gone`. Added `ServiceNameError`.

- Added: services, part A3. A place derived from one with services gets fresh instances of its own by default, on a
  network of its own, from the recorded image ids and started before its container (`DeriveRequest.WithoutServices`
  turns it off); they count against `MaxHeld`, and a derive past it is refused with nothing left. A rest removes them (their
  data does not survive; the network stays for the stopped container) and a reopen starts them fresh, the starts
  continuing. A plan run may name services (`Plan.Services`, with what they depend on): fresh instances on a network of
  the run's own, started after the build step, joined by every run step (`container.Config.ServicesOf`), read into
  `RunResult.Services` and removed however the run ends. The place's own services are never a run's. Also fixed: a make
  that failed after its services started gave their share of `MaxHeld` back twice. A run holds a lock on its services
  (`container.LockServices`) from before they start until they are gone, so the orphan sweep cannot take a live run's
  services, however long it lasts; a run's services are fresh for each run and shared by its commands; `MaxHeld` counts
  within one maker process. Errors from the compose reader and `ValidateServices` never quote a value of the file
  (environment values, commands, healthchecks, users, paths, durations, sizes, ports); they name services, keys and lines.

- Added: services, part A2. `checkout.DockerMaker` runs a request's `Services` beside the place (clone and rw mode) and
  implements the new optional root interface `ServiceRunner` (`Services`, `ServiceLogs`, `RestartService`, with `ServiceStatus`, `ServiceLog`, `ErrNoService`, `ErrServiceStarting`). `DockerOptions.Services`
  (`ServiceOptions`: caps and the image list, `ReadyWithin`, `VolumeBytes`, `MaxHeld`). The `container` package makes the
  environment (`StartServices`, `AttachServices`, `SweepServices`, `RemoveServices`, `ServiceSpec`): an internal `<name>-svc`
  network, size-capped volumes, each service by its image's content id, with a state read, logs and restart;
  `Config.ServiceNetwork` and `ServiceNames` put a place on it. The place statement lists `Place.Services` and a place with
  services and network none reports the new network mode `internal`, which a consumer that checks the mode must accept.
  `<name>-net` is now made with `--ipv6=false`. Not yet: services for derived places and plan runs, and pulling.

- Added: services, part A1 (`docs/services.md`). The root has the plain data a maker is given to run services beside a
  place: `Service`, `ServiceHealthcheck`, `ServiceDependency`, `ServiceVolume`, `MakeRequest.Services`,
  `ValidateServices` with `ServiceCaps` (counts, per-service and total limits, the program's list of images, which fails
  closed) and `DefaultServiceCaps`, and `ServiceOrder`. A new nested module `compose` (on `go.yaml.in/yaml/v3`) reads a
  docker compose file into services by a closed list of honoured, overridden and refused keys (`Read`, `ReadFile`).
  Nothing runs a service yet. A release now has four tags, so `make release` pushes the branch with the three nested
  modules' tags, then the root tag, since GitHub creates no events for a push of more than three tags.

## v0.0.23 - 2026-12-19

- Added: a peer's place (`docs/peer-place.md`). `PeerPlaces` in the root, implemented by `DockerMaker`: `Rest` (stop a
  derived place's container, keep the place), `Reopen` (start it again; `ErrNotResting` otherwise), `Drop` and `Derived`
  (each child with its state: working, resting, held, brought, gone). A derived place whose session ended without a return
  rests, counted against the cap, and `Sweep` keeps it while its parent lives and it is younger than
  `DockerOptions.RestingMaxAge` (24 h), instead of abandoning it; `Swept.Why` says why. A parent's `Return` or `Abandon` ends
  each child, reports them in `Returned.Derived`, and records a bounded tombstone, so the child's next call returns
  `*ParentEndedError` (`ErrParentEnded`). Deriving from a derived place is `ErrNotDerivable` wrapping `ErrDerivedDerives`.
  `container.Container.Stop` and `container.WithStart`. New options `RestingMaxAge`, `MaxTombstones`, `TombstoneMaxAge`.
- Added: `BringerAs.BringAs(ctx, into, from, as)` writes `refs/remotes/derived/<as>/...` directly, so no id the maker holds
  for a derived place reaches the parent's repository. The held repositories stay after a bring, and a repeated bring checks
  the refs and writes again those the parent lost or moved (`Brought.Rewritten`; `Brought.Missing` for what it cannot
  restore). The disk is bounded: a parent keeps the held repositories of its newest `DockerOptions.MaxBroughtKept` (4) brought
  children, and `DerivedChild.Refetchable` says whether a brought child's work can still be fetched again.
- Changed: a derived clone's branch is `derived`, not `derived/<id>`; the notes and errors returned to a parent name no child
  id; `Derived` gives a gone child's reason from its tombstone; `Sweep` finishes a derived place whose return began by
  returning it, not by abandoning it.

## v0.0.22 - 2026-12-18

- Added: the pattern grammar of `Plan.Restore` and `Plan.Remove` has one owner, the root's `RestorePattern`
  (`ParseRestore`, `Matches`, `Anchor`), which `Plan.Check` and `checkout` use, with two new forms: `**/<glob>`
  (`**/*_test.go`, `**/conftest.py`: a glob in the final segment, at any depth) and `**/<dir>/**`
  (`**/testdata/**`). `Plan.Check` now refuses a glob character anywhere else, as `checkout` already did. A brace is refused in
  every form and `[!` in a glob (negate with `[^...]`, as `path.Match` has it). `checkout.DefaultMaxKeptRuns`
  is the default behind `KeptRuns()`.
- Changed: `RunResult.Changed` lists the paths that differ from the pin and were not restored, so a new file that
  matches a `Restore` pattern but is not in the pin is kept and listed.
- Added: `PinReader` (`PinHas`, at most `MaxPinPaths` paths): whether each path is a file in the pin of a running
  place, read on the host with no container; `DockerMaker` implements it. `DockerMaker.KeptRuns()` says how many
  runs' output a place keeps.

## v0.0.21 - 2026-12-18

- Added: one name for a place's tree that the place cannot bend. `Make` and `Derive` record the text of each
  clone's `.git/info/exclude` in the manifest (`excludes`), and a new script names the tree from the tracked
  `.gitignore` files and those recorded rules, never the place's own exclude file. The root gains `TreeNamer`
  (`Tree(ctx, from)`, with `RepoTree`, `ErrTreeTooLarge` and `DockerOptions.TreeTimeout`), `RunResult.Trees` and
  `ReturnedRepo.Tree`; `Run` and `Derive` snapshots use the same script. A place made before has no name
  (`Tree` is `ErrNoTreeName`), and `Run` on it works with no `Trees` and a note. The script's scratch files
  carry a suffix chosen for each call, and the place's `.git/config` cannot change the name. See `docs/derive.md`.
- Added: a repository whose exclude text is over 64 KiB records no rules (the recorded text reaches the place
  as one argument): `Made.Notes` says it has no tree name, and it behaves as a place made before (`Tree` is
  `ErrNoTreeName` naming it). `ReturnedRepo.Unnamed` lists the refs a return carried other than the head `Tree`
  is of, such as a branch committed in a linked worktree.
- Changed: a clone-mode `Return` of a place with recorded rules commits leftover work by the same rules, not
  the place's own `.git/info/exclude`, so returned content changes for such places: a file the agent hid
  through that file now comes back, and an agent that deletes the maker's lines from it no longer carries
  mount points or copied files back. rw mode and places made before keep the old behaviour.

## v0.0.20 - 2026-12-18

- Security: `checkout`'s `Make` with a `From` branch checked the branch's tip out
  on the host with the person's git configuration, so a filter driver of theirs,
  such as git-lfs's, could run over files an earlier agent chose. The checkout
  and the index and tree calls after it now run with none of the person's
  configuration (`Git.NoPersonConfig`), and so does the recomputing of the start
  tree of a resumed repository that holds nested clones, which also ran their
  clean and process drivers. A resumed place therefore gets a file
  that a filter keeps, such as one kept by lfs, as its stored pointer. The
  person's own tree, with no resume, is checked out as before.
- Added: the root package gains the optional maker interfaces `Deriver`,
  `PlanRunner` and `Bringer`, with their request and result types
  (`DeriveRequest`, `Baseline`, `Plan`, `RunResult`, `StepResult`, `Brought`),
  their `Check` methods, `PlanOut` and the errors `ErrNotDerivable`, `ErrNoPin`,
  `ErrTooManyPlaces` and `ErrWider`. `checkout`'s `DockerMaker` implements them. The design is
  `docs/derive.md`.
- Added: `checkout`'s `DockerMaker` is a `Deriver`: `Derive` makes a clone-mode place
  from a snapshot of a running one, with the source's image, runtime, user and
  ecosystems and its limits and network or narrower ones, and the source keeps
  running. A request with a `Baseline`, a source in rw mode or itself derived and
  a source with nested repositories are refused. `Abandon` and `Return` of a source
  first abandon the places derived from it, and a derived place's own `Return` is
  refused for now. A source whose location holds several sibling repositories derives;
  `Sweep` removes the temporary directory of a `Derive` that died. See `docs/derive.md`.
- Added: `Return` of a derived place holds its work in `returned/<clone>.git` instead of
  landing it, with the person's repository untouched (`ReturnedRepo.Held`), and
  `DockerMaker` is a `Bringer`: `Bring` writes the held work into a running place's clone
  as `refs/remotes/derived/<from>/<name>`. Ending the source drops work not brought.
- Changed (root API, before release): every path of a plan is relative to the location: a command's `Dir`,
  `Restore` and `Remove`. `Baseline.Build` is a list of `PlanCommand`, and the baseline's own `Dir` and `Env`
  are gone; its key is computed from the commands with their environments sorted. `CommandResult` has `Ran`,
  a step lists one result for each of its commands, and `Exit` means something only for a command that ran
  and neither timed out nor overflowed. A build command that ends the step's container leaves the rest with
  `Ran` unset and a note; a docker failure with the container running is an error. The build step is
  documented as one trust unit.
- Changed: a place that is being ended refuses new runs (marked before its runs are cancelled), and the mark
  is cleared on every exit; the cap counts every run directory from its manifest, so a crashed place or run
  holds its slot until a `Sweep`, which the error says; `DockerOptions.MaxKeptRuns` (default 8) bounds the
  kept run output of a place; `baselineFor` touches a baseline under the baselines' lock and `Sweep` never
  removes one taken in the last minute.
- Changed (root API, before release): `Plan.Build` and `Plan.Run` are lists of `PlanCommand` (`Argv`, `Dir`
  relative to the work directory, `Env` by name), and the plan-level `Dir` and `Env` are gone. A step's result
  lists one `CommandResult` for each command it started (`Exit`, `Output`, `Bytes`, `Overflow`, `TimedOut`), each
  command with an output file of its own and no marker lines; the output bound is still the step's, counting
  every command. The build step's commands run by exec in its one container, so their statuses are docker's.
- Changed: the host reads a baseline build's status file through an `os.Root`, without following a link or
  blocking on a FIFO, takes a regular file of at most 4 KiB, and reports anything else as unknown
  since a container writes that directory. `Bring` no longer takes the
  turn of the returned place, only the one it brings into, so it cannot wait on the end of its source.
- Changed: ending a place (`Return`, `Abandon`) first cancels the runs on it and waits for them, and a run
  never makes the place's directory again; the cap counts from the manifests, not by probing locks; a
  baseline's age is the time since it was last taken, a baseline a run names is kept, and `Sweep` takes the
  baselines' lock; `Sweep` removes a returned derived place whose source is gone and names the held heads it
  dropped; the in-place fetch of `Bring` has a timeout; a failed `Derive` gives back the state lock before it
  cleans up.
- Added: `DockerMaker` is a `PlanRunner`: `Run` derives a tree from a running place, lays out
  the paths a plan removes and restores from the pin, runs its build step in one container and
  each run command in a container of its own over a private overlay of the built tree, all with
  no network, and keeps the steps' output and the regular files of `{out}` in the place's
  `runs/<n>/` (`RunResult.Dir`). New option: `DockerOptions.PlanTimeout`. `Sweep` removes a
  run's directory nobody holds, and ending the place removes its runs.
- Added: `Derive` takes a `Baseline`: per-place caches filled by commands the caller names, run
  at the pin in a container with no network and kept under `StateDir/baselines/<key>`, which a
  derived place's per-place caches lie over as overlays and which is never written again. New
  options: `DockerOptions.MaxPlanOutput` and `BaselineMaxAge`. See `docs/derive.md`.
- Added: `DockerOptions.MaxPlaces` (default `DefaultMaxPlaces`, 8) bounds the places a
  maker's state directory holds at once; `Make` and `Derive` past it return
  `ErrTooManyPlaces`.
- Added: `checkout`'s `Make` keeps a pin of each clone's start tree: a bare
  repository `pin/<clone>.git` in the place's state directory, with the start
  tree as `refs/pin/start`, written by the host before the place starts. The
  manifest gains `pin` and `pin_from` for each repository. A place made before
  has neither, and loads as before. Nothing reads the pin yet; it is the base
  of `Derive` (`docs/derive.md`).

## v0.0.19 - 2026-12-16

- Fixed: `checkout`'s `DockerMaker.Sweep` could mistake a place that another
  `Make` was starting, between its directory and its manifest, for a dead one,
  and lock or remove its directory, so that `Make` failed. It now waits for that
  `Make`, by the state lock, and reports the place busy. A place whose directory
  is gone by the time the sweep reaches it is no longer reported failed.
- Fixed: `remote`'s server frees an `Exec`'s key before it sends the last frame,
  so a cancel after the reply is `no_process`, not a success that did nothing.

## v0.0.18 - 2026-12-16

- Changed: `checkout`'s rw mode holds `.husky` read-only. Before, a place
  could not write `.husky/_`, which git config names, but could write the hook
  files it runs, such as `.husky/pre-commit`, which then ran on the person's
  machine at their next git command. An existing `.husky` at the top of each
  cloned repository is now read-only, and so is the directory above a
  `core.hooksPath` that ends in `_`. rw mode is refused when that directory is
  the location or the top of the repository that names it, which cannot be
  held alone. In the place, a checkout, stash or merge that changes a file
  there fails with a read-only error, and a `.husky` that is a symbolic link
  now refuses rw mode. This keeps the hook files as they are, and no more:
  husky runs them with the tree's `node_modules/.bin`, which the place writes,
  first on the `PATH`, and `Made.Notes` says so. Other hook managers' files and
  the scripts a hook calls stay writable too; clone mode closes all of these. A
  place already made keeps its mounts: return it and make a new one.
- Changed: an rw place with a husky directory has `HUSKY=0` in its environment,
  so husky's installer does not fail on the read-only directory. A `HUSKY` in
  the maker's environment is kept instead, and an `ExecArgv` command that gives
  `HUSKY` is then refused; with the default alone, a command's `HUSKY` wins.
- Added: `checkout.RWPlan.Husky`, the husky directories a plan holds.
- Changed: `checkout.PlanRW` takes the repositories rw does not clone, after the
  cloned ones.
- Fixed: rw mode said a repository it does not clone (shallow, unborn and so
  on) was read-only, but held only its `.git`, so its hooks could be written.
  It is now read-only whole, and a cloned repository inside one refuses rw mode.
- Fixed: an rw place left its pin, a `refs/workspace-pin/` ref, for good in a
  submodule it did not clone.
- Fixed: rw `Make` failed on a container path given twice when
  `core.hooksPath` was inside `.git`, when an include file lay in the hooks
  directory, or when a repository lay in it.
- Changed: the rw refusal of a submodule with no folder names `git submodule
  update --init`.

## v0.0.17 - 2026-12-16

- Added: `container.Config.SecretEnv`, the names of variables whose values are
  secret. An environment entry of `Env`, or of a command's env, with a listed
  name is given to docker as `-e NAME`, and its value goes in the environment
  of the docker process that takes the command line, never in the command line.
  `Validate` refuses a name that is not a variable name, one given twice, and
  one that would change the docker command itself (`PATH`, `HOME`, `TMPDIR`, the
  proxy variables, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `GLIBC_TUNABLES`,
  `HOSTALIASES`, `LOCALDOMAIN`, `RES_OPTIONS` and `BASH_ENV`, and the prefixes
  `DOCKER_`, `LD_`, `DYLD_`, `SSH_`, `XDG_` and `GODEBUG`; the list cannot be
  complete, since a value is put in the docker command's own environment, so a
  name that a docker wrapper reads is the caller's to avoid). `New`, `Run`, `RunStream`, `Container.Exec` and `ExecStream` carry
  a secret; `RunArgs`, `RunArgsVia`, `OneShotArgs`, `OneShotArgsVia`,
  `ExecArgv`, `ExecArgvStdin` and `Container.ExecArgv` return arguments alone
  and refuse an entry with a secret's name.
- Added: `container.EnvDocker`, a `Docker` with `RunEnv`, which runs docker with
  variables added to its environment, and `CLI.RunEnv`, which `CLI.Run` now
  calls with none. A configuration with a secret entry on a `Docker` that is
  not an `EnvDocker` is refused before anything is made.
- Added: `container.NewStarter` and `container.Starter`, an
  `agentworkspace.Starter` over docker (reach all). Every `Start` and every
  `Exec` makes a container of the configuration of its own, named
  `agentworkspace-proc-` and random digits, which ends with the process and so
  ends everything the process started; two processes share only what is
  mounted. The program is looked up in the created container before anything
  runs (a missing one is `fs.ErrNotExist`), the work directory's files are the
  host directory its bind mount names (none, as `errors.ErrUnsupported`, for a
  volume, a tmpfs or the image's own), a secret's value goes to `docker create`
  alone, and an allow network's sidecar is made before the container and ended
  after it. A terminal is `errors.ErrUnsupported`. The name prefix is reserved:
  `New` refuses it, and `Sweep` and `Remove` treat a leftover as a one-shot's.
  Its `Descriptor` carries an instance, 16 random hex digits made once, which
  names the starter: every process's container is gone with its process, and
  what lasts is what is mounted. `Close` of a process whose program has ended,
  while docker's client is blocked writing output nobody reads, sends SIGINT,
  finds from docker that the program is not running, and closes that output (a
  signal docker says it did not deliver is not counted as sent, so an exit of
  130, 143 or 137 that is the program's own is kept); a process
  is not seen to exit until its output has been read or `Close` is called. A
  `Command.Stream` slows the process as it is slow while the process runs; once
  the process's end begins (its `Timeout`, its context, `Close`) or `docker
  start` has returned, the Stream has a few seconds in all to be written in
  (time it is idle does not count), and the rest of the output is discarded, so
  a `Write` that does not return holds up neither the end nor the removal, and
  may still be running after `Exec` or `Close` has returned. The starter notices
  an exit when `docker start` returns: a program that exited while its Stream's
  `Write` is blocked with more output to copy is waited for until the context,
  the timeout or `Close`. Output discarded so from a command that ended by
  itself is `ErrCutShort` beside `Exec`'s `Output` and status (`Local`'s `Exec`
  waits for a blocked `Write`); `Process.Wait` does not report it, as `Local`'s
  does not. A timeout, a context and a `Close` keep their own results, and a
  `Write` that fails is no error, the Stream just not written again. A
  process's `Wait` is -1 for a signal the starter sent, and for 137 once any was
  sent (kata ends a process asked to terminate with SIGKILL). The
  real-docker tests are `TestDockerStarter...`, run on the image of
  `AGENTWORKSPACE_STARTER_IMAGE`.
- Added: a `Starter` keeps what each bind source was when `NewStarter` made it
  (the source held open, so its inode cannot be reused, and its `Lstat`), and
  before each `docker create`, right before `docker start` and once the
  container runs refuses the start, with an error naming the path and saying it
  was replaced since the starter was made, when the source is gone or is another
  file or directory (renamed away and replaced, removed and made again, a
  link); a container made for it is ended and removed. Without it the starter's
  files, held by descriptor, and the container's, resolved by path by docker,
  could differ. Docker resolves a mount's path at `docker start`, so a window
  remains from the check before the start to that resolve: a replacement seen
  after the start is refused, but the program may have run for that moment, a
  short command even to its end, and a source swapped and swapped back between
  two checks is not seen.
- Added: `container.SecretEnvLabel`. `New` records the names of `Config.SecretEnv`,
  never a value, in that label, on every container, empty when there are none
  (a container inherits its image's labels, so an image's value is always
  overwritten), and `Attach` reads them back into the attached
  `Config.SecretEnv`, so `Exec` on an attached container passes a listed name as
  `-e NAME` with its value in docker's own environment, as on a container `New`
  made, where it used to put every env entry, a secret's value too, in docker's
  command line. A malformed label (an entry that is not a variable name, one
  twice, one docker reads) is an error from `Attach`, which never quotes it. An
  `Exec` with no env entry of a listed name passes nothing for it (the container
  holds what `New` gave it), as on a container `New` made; a container made
  without `SecretEnv` still has none, and its attached `Exec` passes every entry
  in the command line.
- Changed: `workspacetest`'s Exec table no longer holds a backend whose reach
  is `all` to a cut-short error when what left the command's group holds its
  output (the two `setsid` cases): its container ends with the command, so it
  has none to report, and it must still return inside the grace when it returns
  no error. Every other backend is held to what it was. That bound is now
  measured from the script's first output (a file it makes, seen by the test),
  not from the start of the Exec, so a slow container start no longer fails it
  (a container's removal is still inside the bound, as the Exec returns after
  it), and the leftover is a script that beats into a file: a backend that
  returns no error while it still beats fails. The interrupted Exec's "kept"
  case cancels a second after the command has run, not a second after the Exec
  began, and both interrupted cases must return within 10 seconds of the
  cancel, where they had 10 seconds from the start of the call (a cancel that
  has not come after 30 seconds fails the case), so a runtime that takes
  seconds to start (kata) meets the table; the real-docker `Run` table runs on
  kata too.
- Changed: no error of package `container` holds an environment value. An
  invalid entry is named by what comes before its `=`, and an entry with no `=`
  by its position (`Validate`, `ExecArgv`, `ExecArgvStdin`, `ImageEnv`), where
  the error quoted the whole entry.

## v0.0.16 - 2026-12-15

- Added: persistent places. `MakeRequest.Persistent` makes a place that lives
  across sessions (`Made.Persistent`, and the manifest's `persistent`): `Sweep`
  leaves a running one `kept`, and `DockerMaker.Persistent(location)` finds it
  again by its location. A place over a location a live persistent place holds
  is refused, persistent or not.
- Added: `ecosystem.ResolveCacheDir`, which resolves a cache's host
  directory for the maker. A literal directory is cleaned; a command's
  directory runs in a fresh empty directory, with a minimal environment
  and a PATH without the project's own directories, killed at a timeout,
  and must print one absolute line, whose symlinks are resolved. A
  credential or a whole home is refused whichever way it came. It returns
  a `CacheLocation` (the path, and whether it is missing) and
  `ErrCacheRefused` and `ErrCacheCommand`.
- Changed: the shipped Go module cache is an overlay, so the place writes
  its own layer over the host's copy, which is never written; npm's cache
  replaces its `_cacache/index-v5` index on ingest rather than merging it.
- Changed: an rw return whose place ended on the start branch fast-forwards
  that branch to the work it landed, and HEAD stays on it; the
  `workspace/<id>/<branch>` branch is removed. It is kept, with HEAD moved to
  it as before, when the branch moved since Make, the work is not a
  fast-forward, or HEAD is blocked, and the note says why.
- Added: package `container`, in the root module and standard library
  only: a container as a place over the docker CLI. It has a `Config`
  (image, runtime and its docker name, user, name, work directory,
  environment, mounts, tmpfs paths with size and mode, network, limits,
  labels) with `Validate`, which refuses a configuration this package will
  not make: a uid or gid 0 user, an environment entry that is not
  `NAME=value` (one with no `=` copies the host's variable), a bind source
  that is a link or goes through one (the resolved path must be given), or
  that is the root, the home directory or one holding it, `/run`, `/var/run`,
  `/proc`, `/sys`, `/dev` or under them, or is or holds a docker socket, a
  path with `:`, `,` or a quote, two
  mounts or tmpfs paths at one target, a runtime name of another runtime's
  family, a name or volume name of one character, a network that is neither
  `none` nor `allow`, and an `allow` with no hosts or no proxy.
  `RunArgs`, `OneShotArgs` and `ExecArgv` are the docker command
  lines that make the container, run a command in a fresh one and run a
  command in it; they return an error, `RunArgs` and `OneShotArgs` validate
  the configuration first, and `OneShotArgs` and `ExecArgv` refuse an empty
  argv. What the arguments set:
  no capabilities, `no-new-privileges`, a read-only root, `--log-driver
  none`, `--network none`, binds as `--mount type=bind` (a missing source
  fails rather than being created), volumes with `volume-nocopy`, tmpfs
  paths with exec and a mode (1777 by default), memory with no swap beyond
  it and CPUs (under kata the `default_vcpus` and `default_memory`
  annotations in their place), a pid limit, and a `nproc` ulimit under
  runsc and kata. `Place` is the
  made part of its place statement; `Docker` is the seam that runs the CLI,
  which streams a command's output and returns its exit code. The lifecycle:
  `New` takes a container's lock, makes it (never reusing one), removes it
  again when it does not start, and waits until it runs; every container
  carries `OwnerLabel` (the lock directory's owner, a random ID the directory
  keeps); `Container`
  has `Exec` and `ExecStream` (the exit code is not an error; cancelling
  ends the docker client only), `Close` (idempotent, `rm -f -v` by id,
  releases the lock), `ID`, `Name`, `Config` (a copy), `ExecArgv` (by id)
  and `Descriptor` (kind `container`, ref the image's content id, instance
  the container's id); `Run` and `RunStream` run a command once in a fresh
  container under a lock of their own, and a cancelled context removes it by
  name after docker returns; `List(ctx, opts...)` reports owner and whether
  the lock is held, `Remove(ctx, name, opts...)` takes the lock first, and
  `Sweep(ctx, labels, recover, opts...)` removes only containers carrying
  the labels, of this owner, with a free lock here, after `recover` returns
  nil (not for a one-shot run's or a fetch's container, which goes with its
  lock file),
  and with the egress its box left (its sidecar, network and rules);
  `DefaultLockDir`; `ImageEnv` and `ImageDigest`. `Exec` and `Run`
  keep at most `MaxOutput` (1 MiB) of each stream, ending a cut stream with
  `[output cut at N bytes]`. The networks are `none` and `allow`; an `allow`
  container runs behind an egress proxy sidecar (the entry after this one) (#56).
- Added: `container.CheckSource`, the check a bind source gets, for any host path
  a caller mounts by other means (an overlay volume's lower directory), which
  also refuses the lock directory; and `container.Attach`, which takes back a
  running container by id under its lock, for recovery.
- Added: `container.CheckLocalEndpoint`, which refuses a docker endpoint that is not this machine's socket, for a caller whose mounts are host paths.
- Added: the egress proxy in `container`, ported from dax's box proxy: `ProxyRules`
  is an allow list of host names (exact, `*.domain` for names below it, or `*` for any)
  plus `Deny` address prefixes the proxy never dials, with `HostAddresses` returning this
  machine's own addresses for the docker host to deny; `NewProxy` and `ServeProxy` serve
  it, `CheckProxy` asks whether it answers, `ReadProxyRules` and `WriteProxyRules` hold its
  rules file, and `ProxyMain` is the body of a hidden subcommand a sidecar runs. The
  sidecar is started by `New` and `Run` for a network `allow` container, with
  its shared egress network, its internal network `<name>-net` (an isolated
  gateway, Docker 28 or newer), and its rules; `Close`, `Remove` and `Sweep`
  clear what a box left, and `New` clears a crashed box's own leftovers under
  its name. The sidecar runs on runc, and a remote docker is refused for
  `allow`. The proxy refuses a host that is not a host name or an address
  without a zone (an IPv6 zone ending in an allowed suffix passed dax's
  match), a zoned address when dialled, and NAT64 addresses; the rules always
  deny this machine's own addresses; the shared egress network keeps its
  containers apart (`enable_icc=false`); a writable bind holding the lock
  directory or the sidecar's program is refused; label keys under the
  package's prefix are reserved; `Remove` checks its name (#56).
- Added: the place statement, RFC 0001 draft 0.5 (section 13, "Place
  statement"): a JSON object describing the place where a workspace's
  tools act, carried as the MCP resource `workspace:///place`. Its
  members (isolation, network, files, secrets, limits, ecosystems,
  toolchains and notes) each carry a source (made, observed or
  declared); only a made statement from the party that built the place
  may relax policy; a reader ignores a member it does not know. It
  answers section 13's open #9. The Go types are `Place` with one
  member type each (`Isolation`, `Network`, `Files` with `Mount`,
  `Secrets`, `Limits`, `Ecosystem` with `Cache`, `Toolchain`, `Note`),
  `Source` with `SourceMade`, `SourceObserved` and `SourceDeclared`, and
  the enumeration constants; `PlaceURI`; `Place.Validate`, `Place.Made`
  and `MergePlace`. Standard library only (#55).
- Added: `fetch`, the engine that brings outside files to a place with no
  network, in the root module and standard library only. A `Request`
  names the argv commands (no shell), their variables with `{staging}`,
  the hosts they may reach (`Options.Hosts` refuses others), the project
  files they start from (`Start`, `Stubs`), the directory they run in,
  the caches they fill and what comes back (`Back`, whole files and JSON
  members) and what refuses (`Refuse`). `Prepare` copies the start files
  out of an `*os.Root` into a work directory, walking the project as the
  box's snapshot does: `Options.Never`, `OnlyTracked` and `Tracked` keep
  it out of directories, and nested repositories, mount points and
  directories past `MaxDepth` are left out too, as are the paths
  `Options.Skip` names, each named in `Skipped` (at most `MaxSkipped`,
  those holding a marker file first, the rest counted in `SkippedMore`;
  `Options.Mark` names the marker files, such as `go.mod`, a skipped
  directory holds directly or one level down). Directories are
  opened without blocking, so a FIFO in place of one is refused.
  It refuses links, FIFOs and devices, files over `Options.MaxFile`, too
  many files, refused content, and a file swapped after the walk; the
  request's `Dir` must be a real directory and is made in the input. Each
  copy is diffed against `Head`, a callback that gives the content at HEAD
  (`Diff`: `Changed`, a bounded `Text` of unified hunks from a Myers
  diff, and `Full`, the file holding a long difference whole), with
  `Options.MaxDiffTotal` bounding the text across files. `Show` escapes
  text that reaches a person and `ShowWord` keeps a path or name to one
  line. A
  `Runner` (`RunnerFunc` adapts a function) runs a `Job` in a confined
  place and returns a `Result` (exit status, bounded output). `Fetch`
  runs once and brings back the changed files into a project directory
  through `os.Root`, all or nothing: staged beside their targets, renamed
  into place, undone on any failure, and an undo that fails is named.
  `BringBack` is the bring-back alone. A failed command or a cancelled
  context brings nothing back. `ExpandStaging` replaces `{staging}` for
  a Runner (#55).
- Added: `ecosystem`, what a language needs in an isolated place, in the
  root module and standard library only, importing `fetch` and never
  the reverse. `Ecosystem` is the contract: `Recognise`, `Toolchain`
  (`Pin.Want` reads a pin), `Caches` (`Shared` read-only or `PerPlace`),
  `Offline` variables, `Dependencies` (a `fetch.Request` built from the
  steps that run with `add`), `AfterFetch` and `Context`. `FromConfig`
  is the generic implementation from JSON (`ParseConfig` is strict:
  an unknown field, such as an ingest, is refused). It refuses a
  credential among the offline variables, a URL with user information,
  a placeholder or a credential in an after-fetch command, and a fetch
  section `fetch` would refuse. `Shipped`, `Defaults` and `Detect` give
  the shipped languages (Go, npm, pnpm, cargo, uv), whose fetch recipes
  run no package code: npm and pnpm install with `--ignore-scripts` and
  `npm_config_ignore_scripts`, uv builds no source distribution
  (`--no-build`, `UV_NO_BUILD`), and no recipe has an ingest. npm's and
  pnpm's offline variables include `COREPACK_ENABLE_NETWORK=0`, so a
  corepack shim in the place does not download a package manager. A cache may
  sit under a variable's directory (`Cache.Under`, as cargo's `registry`
  and `git` under `CARGO_HOME`, which keeps its credentials out; an
  offline variable may start with `{home}`, the place's home, which
  `ExpandHome` fills in, while a cache's host directory never holds it),
  be given as an overlay (`Cache.Overlay`), be read through as a read root
  (`ReadRoot`) or have paths replaced per place (`Replace`). `Recognise`,
  `Detect` and `Pin.Want` read through an `*os.Root`, refusing links out,
  FIFOs and devices. `Member` and `ObservedWarm` give an ecosystem's
  place member, made and observed, from the cache directories the maker
  resolved. `KEY` and `access_key` count as
  credential names (#55).
- Added: `ecosystemtest`, the conformance table every `ecosystem`
  implementation holds to, in a place with no network: `Run(t, eco,
  place, fetchRunner, Case)` checks that a warm cache builds, a cold one
  fails fast, a fetch and its after-fetch step build, and that no run
  reaches the network or writes a shared cache. `Place` and `Command`
  are the place's contract, and `FakePlace` and `FakeFetch` are the
  offline fakes the table ships with. `Case.Home` is the place's home
  (`/home/user` when empty), and `Case.Caches` names a warm host copy of
  each cache. `Command.Home` and `Command.ProjectDir` give the home and
  the project's host directory, and `Mounted.Dir` and `Mounted.Place` give
  a cache's host directory and where the place sees it. A real runner
  bind-mounts `ProjectDir` and each cache's `Dir` at its `Place`, read-only
  when the cache is shared and as an overlay when `Mounted.Overlay`, with no
  network. After a fetch, a cache's staged directory replaces its warm copy
  only when the fetch filled it. The shipped languages pass it on real
  containers (`TestDockerEcosystem`, below) (#55).
- Added: `container.FetchRunner`, `fetch`'s first real runner: a `fetch.Runner`
  that runs a job's commands in a fresh container made from its template
  `Config`, with the job's input and staging mounted read-write at
  `/fetch/input` and `/fetch/staging` (resolved through their links), no
  network for a job with no hosts, and an allow network through the
  template's `Proxy` for one with hosts. The job's directory must exist under
  the input. The result keeps the last `fetch.MaxOutput` bytes of both
  streams. A clean job removes its lock file, and `Sweep` removes a fetch
  left behind without `recover`. `ProxyRules` entries and `Network.Hosts` may
  name a port (`example.com:8443`, `*.example.org:443`; not `*`); an entry with
  none takes ports 80 and 443. A writable bind of `DefaultLockDir()`, or of
  where it would be, is refused as the lock directory in use is (#56).
- Added: `TestDockerEcosystem` runs the ecosystem conformance table on real
  containers for go, npm, cargo and uv under `-tags docker`, with
  `AGENTWORKSPACE_ECOSYSTEM_IMAGE` naming the image (it skips when unset) (#56).
- Added: the `Maker` contract (`maker.go`): what turns a location on the
  computer into a workspace place and carries the work back as git objects,
  the types every backend and the MCP mapping share. A request names the
  directory the person started in (`Workdir`), which the place starts in, and
  `Check` refuses negative limits, a runtime other than runc, runsc or kata,
  and a path that is not clean. A model may ask only a `FetchRequest` (an
  ecosystem, a directory and packages to add). The design is
  `docs/checkout.md`.
- Added: `checkout`'s `Sweep` and rerun: `Sweep` finishes each place a crash
  left, by its state (unmade, kept, returned, abandoned, busy, or failed with
  the reason), and a place whose container is gone or stopped is packed again
  in one-shot containers over its volumes, as a return does when its own kill
  cannot finish. A return or an abandon on a container that is closed, gone or
  stopped skips the kill and lands what is saved; `Abandon` records that it
  began before it packs; `Swept.Returned` carries each return's result; a
  place ends only when its cleanup had no error; a return's kill counts
  zombie-only passes as clean and gives up on zombies after 20 passes; a
  failed commit is tried once more alone, and a retry that cannot finish
  leaves its repositories uncommitted for the next return (`docs/checkout.md`,
  Return and Recovery).
- Added: `checkout`'s docker maker runs `Fetch`: an ecosystem's fetch brings
  the files it changes back into the clone that holds the directory, all or
  nothing, through its runner (`DockerOptions.FetchRunner`, by default a
  `container.FetchRunner` over the docker seam, reaching the fetch's hosts
  through `DockerOptions.FetchProxy`), then runs the ecosystem's after-fetch
  steps in the place. `DockerOptions.Ecosystems` names the maker's ecosystems,
  and `Made.FetchHosts` gives each one's hosts. The manifest records those
  hosts (`fetch_hosts`), and a fetch reaches only the hosts recorded for its
  ecosystem, so a config change after Make cannot widen it. The result's
  `Diffs` give the diff of each file the fetch brought against its content at
  the start head, each cut at 16 KiB and all at 64 KiB. Staged caches are kept
  for a later step; no cache is brought into the place yet.
- Added: `checkout`'s rw mode: `Make`, `Return`, `Abandon` and `Sweep` in rw
  mode. The place mounts the person's own repositories writable, so it is not
  isolated from them. Return packs the place, checks each git directory's
  identity before host git runs, disables the git entries the session made by
  one rename each (named in the notes with the rename that restores them),
  lands the work as `workspace/<id>/<branch>` and moves HEAD only when that is
  safe. An rw place whose container cannot be stopped or is gone, with unpacked
  work, has no rerun recovery: it is not recovered, and everything is kept
  (`docs/checkout.md`, rw mode). `Fetch` in rw mode is not built yet. rw mode is refused on kata when a file would be mounted over a file in a writable directory, which kata would empty on the host.
- Fixed: `checkout`'s round 9: a rerun pins the commits of lost detached
  worktrees and removes an earlier one-shot container first; `LostWorktrees`
  are remembered across returns; a read-only directory is removed with the
  tree; a place being abandoned is not returned; after-fetch steps run with the
  image's PATH; and `Tracked` asks the start head, not the clone.

- Fixed: an rw return moves each of the person's worktrees' HEAD only to the
  work the place's own HEAD of that worktree names (read from the state
  directory as data), never to the first landed branch. A linked worktree's
  commit or a switched-back branch no longer moves the main checkout's HEAD,
  the index is reset without refreshing its stat information, and the staged
  check sees submodule pointers `.gitmodules` ignores. A bare-looking directory
  in the person's tree at Make keeps its HEAD at the return.
- Changed (breaking): `checkout.DockerOptions.Network` is replaced by `Networks` (the modes a request may name) and `PlaceProxy` (the egress sidecar an allow place goes through); a request names its network in `MakeRequest.Network`.

## v0.0.15 - 2026-12-11

- Added: read roots, directories outside the workspace a caller may
  read and never write (a module cache, say). `ReadRooted`, an
  optional interface of a `Workspace`, `ReadRoots() []string` and
  `ReadRootFS(dir string) (fs.FS, error)`, offers them, spelled as the
  workspace's processes see them; `ReadRootsOf(ws)` asks any workspace.
  A root's FS keeps `FS`'s rules: no open blocks, and an absolute name,
  `..` or a link out of that root (into the workspace too) is
  `ErrOutside`, as is a dir that is not a root. The workspace's own
  methods (`FS`, `WriteFile`, `Remove`, a command's `Dir`) never reach
  a root. `Local` offers the dirs `WithReadRoots(dirs...)` names, each
  through an `os.Root` opened at `NewLocal`, which fails on a dir that
  is relative, missing or not a directory, `/`, `$HOME` or above it,
  the workspace, above it or inside it, a `WithFollowLinks` dir or one
  overlapping it, or a path with a `.ssh`, `.aws` or `.gnupg` element
  (by its given and its resolved path); a second spelling of one dir
  is dropped. `workspacetest.RunReadRoots` and `ReadRootLayout` are
  the tables a backend that offers roots keeps. remote, and so tunnel,
  carries a served workspace's roots: the info route names them
  (`readRoots`, `[{dir, links}]`) to a principal holding `read`, and
  `GET /v1/roots/{stat,lstat,readlink,readdir,file}?root=R&path=N`
  reads one through the served `ReadRootFS`, under `read`, with no
  write route. Every remote client is `ReadRooted`; its `ReadRoots` is
  nil when the server names none (no roots, no `read`, a server from
  before them). mcpworkspace does not carry roots yet.

## v0.0.14 - 2026-12-07

- Added, experimental (after agenttool's RFC 0002, Tasks and Events,
  Part I "Refs"; it may change with that draft): durable refs to a
  started process, so a resumed session can end what a killed program
  left running. `Durable`, an optional interface of a `Process`,
  `Ref() (json.RawMessage, bool)`, names the process's work as a JSON
  object whose `kind` member names its form; `Reaper`, an optional
  interface of a `Workspace`, `EndRef(ctx, ref) (what string, err
  error)`, ends what a ref names when it is still that work, by the
  ladder and as far as `Reach` goes, and says what it found and did.
  `RefOf` and `EndRef` ask for them, `EndRef` being
  `errors.ErrUnsupported` on a workspace that is no `Reaper`. `Local`
  implements both on Linux while `/proc` is its own: its ref, kind
  `RefKindLocalGroup` (`"local-pgid"`), holds the host
  (`Descriptor().Host`), the boot ID, the process group's ID and its
  leader's start time, and `EndRef`, from any `Local`, ends the group
  and the descendants that left it only when the host and boot match
  and the leader still runs with that start time. Another host, another
  boot, an ID another process holds now, or a leader that has exited
  (whose group's ID could since name a later group) ends nothing, with
  no error, and `what` says why. Elsewhere `Ref` is false and `EndRef`
  is `errors.ErrUnsupported`. remote, tunnel and mcpworkspace, whose
  processes end with their client's session, implement neither.

## v0.0.13 - 2026-12-06

- Added: `WithFollowLinks(dirs ...string)`, a `LocalOption`, and
  `Local.FollowLinks`. A symbolic link inside a `Local` workspace that
  leads, absolute or relative, into one of the named directories is
  followed as though its target were in the workspace: reads, listings,
  stat, lstat, readlink, writes (and the directories above them),
  removes and a command's `Dir`. Each directory must be absolute and
  exist; `NewLocal` resolves it and opens it as an `os.Root` of its
  own, and every act goes through one of the roots. Inside a followed
  directory a link or a `..` is followed only into the workspace or
  another followed directory, at most 40 links a name; every other way
  out is `ErrOutside` as before. Without the option nothing changes.
  remote, tunnel and mcpworkspace have no such option. RFC 0001 §2 says
  a backend may be configured so.

## v0.0.12 - 2026-11-05

- Changed: a program not found, by Exec or by Start, is
  `fs.ErrNotExist` on every backend and over every wire, naming the
  program as given (#46). `Local`'s refusal of a bare name no `PATH`
  entry has was an `*exec.Error` alone, which remote, the tunnel and
  mcpworkspace carried as *other*; it is still `exec.ErrNotFound`.
  RFC 0001 §5 states it (draft 0.4), and `workspacetest.Run` and
  `RunStarter` check it.
- Changed: a command's `Dir` that exists but is not a directory is
  `fs.ErrInvalid` on every backend and over every wire, before anything
  runs (#48). `Local`'s refusal had no kind, so remote, the tunnel and
  mcpworkspace carried it as *other*. RFC 0001 §5 states it, and
  `workspacetest.Run` and `RunStarter` check it.
- Added: `ErrCutShort`, the kind *cut-short* (#49). An Exec whose
  command exited while something it left running held its output open
  past the two-second wait returns the output so far and the command's
  status beside an error that is `ErrCutShort`, and still
  `exec.ErrWaitDelay`, so a caller testing for that holds on every
  backend now, remote's and mcpworkspace's clients included. Behaviour
  change: `Local` and mcpworkspace's `Exec` returned
  `exec.ErrWaitDelay` with no Output, and only for status 0; with
  another status they returned the Output with no error. remote carries
  it as code `cut_short`, beside the output in the exec reply's last
  frame (an older client reads it as an error of no kind and loses the
  output), and
  mcpworkspace as kind `cutshort` (`wire.KindCutShort`). RFC 0001 §2
  and §6 state it; both wire corpora carry it; `workspacetest.Run` and
  `RunExec` check it.
- Changed: what an Exec's command left running when it exited ends at
  the workspace's Close at the latest, by the ladder and as far as
  `Reach` goes (#45). `Local` remembers each such Exec's group and the
  descendants it found, looks again at each every 250 ms so a member
  started since is remembered, and its `Close` ends them, waiting
  through the ladder: at least two seconds after a `cmd &`, which ignores
  SIGINT. It signals the group by its ID only while a process it
  remembered still holds that ID, and only where it reads a process
  table (Linux, while /proc is its own); on macOS what an Exec leaves
  still outlives Close. A member whose finders all exit within 250 ms of
  its start escapes, and an Exec still running at Close ends what it left
  as it returns, which may be after Close.
  remote's served workspace ends them at its own close, which is the
  program's; mcpworkspace's composed Exec already ended them at its
  return. RFC 0001 §6 and §8 state it. Added: `workspacetest.Run`'s
  `ExecLeftoversEndAtClose` table and `RunExec`'s "leftovers end at
  close" case, cases for cut-short with a status other than zero and for
  a missing `Dir` (*not-exist*), and `CloseServed` on `Backend` and `ExecBackend`, to
  close the workspace a wire's client is served by. Local's looks read
  the process table once for every kept group, forget a remembered
  process two reads in a row miss, and let a group go after two looks
  in a row find nothing of it running (or cannot read the table); the
  watch stops once nothing is kept. Where the group cannot be told
  after the command exits (reach *group*), RFC 0001 §6 does not hold a
  backend to the rule, and the leftovers case skips for such a backend
  when the leftover outlives the close.

## v0.0.11 - 2026-11-01

- Added: the wire corpus (#42). `testdata/wire/remote.json` and
  `mcpworkspace/testdata/wire/mcpworkspace.json` hold request and reply
  exchanges for each wire, over a layout each file describes: the
  files, writes, exec (a keyed one cancelled among them, with
  `interrupted` and the output it wrote before the cancel), sessions,
  processes (pipes, wait, signal, a cancel that keeps the output so
  far, close), a terminal (its standard error merged, its lines ending
  `\r\n`), a connect, the servers (listed with `secrets`,
  started, not offered), and every error kind and a refusal of none;
  not yet remote's stderr route, a successful resize or a lease's
  lapse, for a server or client in another
  language to check itself without Go. `TestTheWireCorpus` replays the
  requests against the reference server (`-update` records the
  replies), and `TestTheCorpusRefusalsMapBack` maps every refusal in it
  back through the reference client and checks no served path is in
  one. RFC 0001 §16 points at it.

- Added: `connect(port)` (#31). `Connector`, `PortConn` (a stream with
  `CloseWrite`), `Connect(ctx, ws, port)` and `Local.Connect`, which
  dials the port on this machine's loopback, and `Forward(ctx, ws,
  port)`, a listener on `127.0.0.1` alone that opens one stream per
  connection it accepts. remote carries a stream as a process of the
  session, `POST /v1/sessions/{s}/connect {port, key}` under `exec`,
  then the process routes (the info route's `connect` says it is
  offered), and its `StarterClient` and `StarterServerClient` are
  connectors; mcpworkspace as `process.connect {port}` and the process
  methods (`wire.MethodConnect`, `Connect` over a `Conn`). RFC 0001 §9
  states it, and `workspacetest.Run`'s `Connect` case checks it.

- Added: terminal mode (#29). `Command.Terminal`, a `TerminalSize`,
  starts a command on a pseudo-terminal of that size as its controlling
  terminal, in a session of its own, its standard error merged into its
  output; closing its input sends `^D`. `Resizer` and `Resize(p, size)`
  change the size. `Local.Start` gives one on Linux and refuses the
  start with `errors.ErrUnsupported` elsewhere, never falling back to
  pipes; a `Stream` beside a terminal is refused, and so is `Exec` with
  one. remote carries it as the start's `terminal` and a `resize`
  route, mcpworkspace as `process.start`'s `terminal` and
  `process.resize` (`wire.TerminalSize`, `wire.MethodResize`).
  RFC 0001 §7 states it, and `workspacetest.RunStarter` has a
  `Terminal` case. The persistent shell of #29 is a tool, and is not
  here.

- Added: `Server.Secrets`, a mark on a listed server the offering gives
  a secret (#23). `Offering.Servers` sets it for a server whose
  `OfferedServer.Secrets` names any; remote's servers route and
  mcpworkspace's `servers.list` carry it as `secrets` (`wire.ServerInfo`),
  with no name or value. It informs a listing alone: a caller must not
  take a server without it to hold no secret. RFC 0001 §11 states it,
  and `workspacetest.RunServerProvider` checks it.

- Changed: `Workspace.Root` is absolute, or `""` when the workspace does
  not tell this side its root, never a partial path (#36). A remote
  client dialled by a principal without `read` gave the root's last
  element as its `Root`, `Served().Root` and `Descriptor().Root`; it now
  gives `""` for each, while the server still sends the last element,
  so an older client dials as before (`.` for a root of `/`, whose last
  element is itself). RFC 0001 §1 states the rule, and
  `workspacetest.Run` checks a readable workspace's root is absolute.

- Changed: mcpworkspace carries the thirteen signals remote does (`HUP
  INT QUIT KILL USR1 USR2 PIPE ALRM TERM CONT STOP TSTP WINCH`, the new
  `wire.Signal*` constants), where it carried `INT`, `TERM` and `KILL`
  (#40). A signal a starter does not carry is now
  `errors.ErrUnsupported` on every backend: `Local`'s `Signal` of an
  `os.Signal` that is no `syscall.Signal`, the remote and mcpworkspace
  clients' of one their wire has no name for, and both servers' of a
  name they do not know (remote answered `invalid`, mcpworkspace an
  error of no kind). RFC 0001 §7 names the required set (`INT`, `TERM`,
  `KILL`, `HUP`), and `workspacetest.RunStarter` sends each and checks
  the refusal.

- Added: the served workspace's reach crosses both wires. remote's info
  route carries `reach`, and `(*remote.Client).Reach` states it, so
  `agentworkspace.ReachOf` on a remote client is the served one's where
  it was `""`. mcpworkspace adds `agentworkspace/process.info {} ->
  {reach?, bounds}` (`wire.MethodInfo`, `wire.Info`), `ProcessInfo`, its
  client, and `Conn.Reach`, where a program puts what it said. A reach
  a client does not know is `""`.

- Added: `mcpworkspace.Exec`, a command run to its end over the process
  methods with `Workspace.Exec`'s rules (#33): its stdin written and
  closed, its output kept or streamed, `TimedOut` from its timeout, and
  the end of its context a cancel whose output is read to the end and
  returned with `Interrupted` beside `ctx.Err()`; a failing `Stream`
  ends the command. Against a server that does not answer the cancel,
  the end of its context closes the process instead, as `Start`'s does,
  and `Exec` still returns `Interrupted`, without what the command wrote
  after the close. `workspacetest.RunExec`, with `Execer` and
  `ExecBackend`, runs `Run`'s Exec table over a backend that carries
  Exec without a whole workspace, and mcpworkspace runs it. Two of the
  table's commands pause between their standard output and standard
  error, which such a wire carries apart.

- Fixed: mcpworkspace carries every error kind of RFC 0001 §2 both
  ways (#38). Its files' errors had five kinds, so `fs.ErrExist`,
  `errors.ErrUnsupported` and `fs.ErrClosed` reached the client as
  other; its process and server methods' errors carried none. The wire
  adds `KindExist`, `KindUnsupported`, `KindProcessDone`, `KindClosed`,
  `KindNoServer` and `KindNoProcess` (`wire.Kinds`), and a method's
  refusal is JSON-RPC error `wire.CodeRefused` (-32011), or
  `CodeNoServer`, with a `wire.Refusal{Kind}` as its data, which the
  client maps back, so `errors.Is` holds as over remote.
- Changed: a refusal crosses either wire by an allow-list, never as the
  served error's text, which may name a path of the serving side's
  machine (#39). A refusal of a kind is the kind's words, or the
  system's for an errno; a cancellation is the context's words; one of
  no kind is "the workspace refused the operation". remote sent the
  served text of a refusal of no kind with absolute paths cut, which
  missed a path after a newline or a tab, as `key=/path`, as a
  `file://` URL or with spaces; mcpworkspace sent its files' and its
  methods' text whole, a cancellation's too, and its exits' error
  text. Both now use `internal/wireerr.Message`. `WithErrorText`, a new
  `ServeOption` of `ServeFiles` and `NewProcesses` (both now variadic),
  sends the text as it is, for debugging. The server's own refusals
  (a malformed request, a bound) keep their words. RFC 0001 §15 states
  the rule for every wire; `workspacetest.Backend.Wire` marks a wire's
  client, and `Run`'s new `RefusalsNameNoServedPath` checks no served
  path crosses.

- Fixed: a `remote` client's `Exec` that its context interrupts now
  returns the output the command wrote until its end, where it returned
  none (#5, the wire half). The exec request carries a key the client
  chooses, the server sends the reply's header once the key is taken,
  and the new route `POST /v1/exec/{key}/cancel` ends the command as a
  hang-up does; the client cancels, reads on to the output frame, which
  now carries `interrupted`, and hangs up only when the cancel is
  refused or late. A key is its principal's: another's cancel is
  `no_process`. An exec without a key is ended by a hang-up, as before.
  `workspacetest.Run` now checks the kept output over remote and tunnel
  too. RFC 0001 §6 states the rule for every wire.
- Added: mcpworkspace's `agentworkspace/process.cancel {id}`
  (`wire.MethodCancel`), which ends a process as the end of its start's
  context does and leaves it in the session's table, so its output is
  read to the end and its wait says `canceled`. Fixed: the end of a
  `Start`'s context, over mcpworkspace, sent a close, which closes the
  input and waits two seconds before the ladder; it now sends a cancel,
  the ladder from SIGINT at once, as RFC 0001 §8 asks, and then the
  close. A server without the method is sent the close alone.

- Added: `Descriptor.Host` and `Descriptor.Instance`, agentsession
  0.14's `workspace.host` and `workspace.instance` (#3). `Local` sets
  `Host` to the system's host name, or to `WithHost`'s, a new
  `LocalOption` of `NewLocal` for machines that share one (it refuses
  an empty name), or, where the system gives none, to a stable name
  hashed from the machine ID; it leaves `Ref` empty. `remote` carries both in the served descriptor (`Served`),
  without the host to a principal lacking `read`. `Descriptor.Ref`'s
  doc no longer lists a host or an instance among what it holds, and
  `Workspace`'s says its methods are safe for concurrent use. RFC 0001
  §12 states which kind sets which, and `workspacetest.Run` checks the
  members and concurrent use.

- Fixed: on Linux, ending a process `Local` started (`Process.Close`,
  the context's end, `Command.Timeout`, the workspace's `Close`,
  `Process.Signal`, and an `Exec` its context or timeout ends) now
  reaches the descendants that left its process group, by `setsid`,
  `setpgid` or a shell's job control, which outlived it before (#32).
  Before each signal `Local` walks `/proc` by parent links, sends a
  descendant that leads a group of its own the signal by that group,
  remembers every descendant it finds (the group's members too, so one
  that leaves the group later is still found, and one a walk could not
  read is kept) by its start time, stops them all before it kills them,
  and returns only once a walk finds nothing it killed still running,
  killing again what it finds, for up to 200 ms. A descendant whose parent
  exited before any signal was sent is still not found. On macOS, or
  where `/proc` is not this process's, `Local` signals the group alone.
- Added: `Reach`, `ReachOf` and `(*Local).Reach`, how far a starter's
  end of a process reaches (`ReachGroup`, `ReachDescendants`,
  `ReachAll`): `Local` is `ReachDescendants` on Linux while `/proc` is
  its own, asked at each call, and `ReachGroup` otherwise. RFC 0001 §8 names the capability, and
  `workspacetest.Run` and `RunStarter` check a `setsid` child is gone
  after a timeout and a `Close`, skipping a backend whose reach is
  `ReachGroup`.

- Added: `Output.Interrupted`. When `Exec`'s context ends while the
  command runs, `Local.Exec` now returns the output collected so far,
  with `ExitCode` -1 and `Interrupted`, beside `ctx.Err()`, where it
  returned nil (#5). A context that ends after the command exited, while
  a child it left holds its output open, leaves its exit status, for
  `Exec` and for a started process's `Wait` alike. A `remote` client returns the same `Output`,
  without the output kept: the wire half of #5 (an exec key and a
  cancel route, so a hang-up keeps the output) is to come. RFC 0001 §6
  states the rule, and `workspacetest.Run` checks it.
- Changed: one ladder ends a process, however it is ended (#5):
  SIGINT, then SIGTERM two seconds later, then SIGKILL two seconds
  after that, to the process's group. `Process.Close` still closes the
  process's input and waits two seconds first. Before, `Local.Exec`
  sent SIGKILL at once on its context's end or its timeout, and a
  started process got SIGTERM then SIGKILL, so a process that ignores
  SIGINT and SIGTERM now takes two seconds longer to end. RFC 0001 §8
  states the ladder and why.

- Fixed (documentation): `Workspace.Env`'s doc comment said the
  environment had "the provider's key and other credentials already
  removed"; no backend removes anything (#37). It now says a workspace
  reports what it was given, nothing added or removed, and that keeping
  credentials out is the program's. RFC 0001 §4 states the rule, and
  `workspacetest.RunStarter` checks that `Env` is what the workspace
  was given.

- Changed: `Local` builds a process's environment itself, the
  workspace's with `Command.Env` over it name by name, each name once
  with the last value given it, rather than leave a repeated name to
  `os/exec` (#41). What a process sees is unchanged; the rule is now
  the contract's (RFC 0001 §4), and `workspacetest.Run` checks it.

- Fixed: `Local.Exec` and `Local.Start` find a bare program name on the
  `PATH` of the environment the process starts with (the workspace's,
  then the command's), as execvp(3) does, and no longer on the `PATH`
  of the program holding the workspace (#4). A relative `PATH` entry,
  the empty one included, is skipped, and with no `PATH` a bare name is
  not found, so a workspace built with an environment that has no
  `PATH` now runs only programs named with a slash. RFC 0001 §5 states
  the rule, and `workspacetest.Run` and `RunStarter` check it.

- Added (documentation): RFC 0001, the workspace contract
  (`docs/rfcs/0001-workspace-contract.md`), draft 0.1. It states what
  the module already promises (names and confinement, files, the
  environment, commands, Exec, processes and how they end, offered
  servers, the descriptor) with MUST/SHOULD wording, the Go,
  mcpworkspace, remote and tunnel bindings as tables, and
  `workspacetest` as the conformance suite. Rules the open issues will
  add are marked "Open: #N", and the places where the code and its doc
  comments disagree are listed as open questions. No API changes.

## v0.0.10 - 2026-10-26

- Fixed (documentation): the `tunnel` package doc's "Proving the hub"
  recipe had the workspace end make its own nonce, and said a MAC that
  reached an impostor could not be replayed to the hub later. Behind
  `ssh -R` it can: the impostor takes the port, collects an upgrade,
  and replays it through the forward once that is back, over a nonce
  the hub has never seen (#25). The recipe now has the hub issue the
  nonce, before each upgrade, in answer to a plain GET the program's
  handler beside the `Hub` serves: statelessly (its age on the hub's
  monotonic clock from a random offset, random bytes, and its MAC
  under a secret the hub makes at start, never the shared key), taken
  over a nonce the hub issued, within a short lifetime, once (a
  bounded cache of taken nonces). Both MACs cover a per-direction
  label, the workspace name the hub enrolls, the nonce and an instance
  id, so a proof for one hub does not pass at another with the same
  key. It says what is left: no channel binding, and an impostor that
  fetched real nonces before taking the port gets a replay within
  their lifetime per upgrade it collects; so the workspace end stops,
  rather than dial again, after `ErrHubProof` in every phase and after
  a few upgrades in a row a hub would have answered and did not, and
  on a nonce answer that rules a hub out. The recipe is now a
  compiled, offline example (`Example_hubProof`), and `WithHubProof`'s
  doc says to end `Serve` from the hook (cancel its context), since
  `Serve` tries again within the lease after a connection that served.
  No API changes.

## v0.0.9 - 2026-10-26

- Fixed: a `remote` process closed right after its start no longer
  loses its standard error (#24). Its `Command.Stream` gets everything
  the process wrote, including what it writes on its way out, however
  soon `Close` follows `Start`. Both ends close the race:
  - the client's `Process.Close` waits for the stream of standard
    error to open (the server's answer to `GET .../stderr`, whose
    headers it sends as soon as it has claimed the stream, as every
    release since v0.0.5 already did) before it sends the close. The
    wait is capped at a grace (two seconds) or the client's timeout,
    whichever is shorter, so headers a proxy holds back, or a dead
    connection, cost each close two seconds, not a timeout. `Start`
    waits for nothing more. Against a v0.0.8 server this half alone
    is the fix;
  - the server serves a closed process's standard error to a stream
    that comes after the close, until a grace after the process's
    exit; once a stream has taken it, another is `no_process`. Until
    it is streamed, or that grace passes, the process counts against
    `WithMaxProcesses`, as a closing one does. A v0.0.8 client, which
    sends the close without waiting, is covered by this half only
    while its stderr request arrives within that grace after the
    exit.
- Fixed: a process's stream or wait that found it just before its
  close took it from the session's table is refused (`no_process`)
  once its streams have ended, where it was served without being
  counted against the stream arithmetic.

## v0.0.8 - 2026-10-26

- Added: `remote.Client.Scopes`, on the `remote.Workspace` interface
  `Dial` returns: the scopes the server said, at `Dial`, the principal
  holds (the info route's `scopes`), a copy. A program can tell whether
  a grant may write before it asks, where it had to probe with a
  `Remove`. They are never empty: `Dial` now refuses a description
  that names no scopes, which no `Handler` sends. `remote.Workspace`
  gains the method, so a type of a program's own that implemented it
  must add it.
- Added: `remote.WithChallenge(value)`, the `WWW-Authenticate` of every
  401 a `Handler` writes (the `Authenticator`'s refusals, a principal
  with no name, no authenticator at all, a served workspace's
  `ErrUnauthenticated`), sent as given; and `tunnel.WithChallenge(value)`,
  the same for the 401s a `Hub` writes for an upgrade it refuses. The
  scheme is the program's, as its authentication is.
- Changed (breaking): a `remote.Handler`'s 401 no longer carries
  `WWW-Authenticate: Bearer` by default; without `WithChallenge` it
  carries no challenge. A program that relied on the `Bearer` default
  passes `remote.WithChallenge("Bearer")`.
- Added: hooks for the application to prove the hub to the workspace
  end before anything is served, where TLS does not (a `ws://`
  loopback URL behind an `ssh -R` forward, whose port any local user
  may bind first). `tunnel.WithHubProof(f)` at the workspace end calls
  `f(req, resp)` with the upgrade as sent and the hub's 101, after the
  101 and before the connection serves a request; an error ends the
  connection and is a refusal (`tunnel.ErrHubProof` wraps it), returned
  from a first dial and tried again within the lease after one that
  connected. `tunnel.WithProofHeader(f)` on the `Hub` adds the headers
  `f(r, name)` returns to the 101, given the request the enrollment
  named workspace `name` for; an error, or a header of the handshake's
  own, refuses the upgrade (500). The package doc shows an HMAC over a
  nonce as the proof (the package ships none), and what it does not
  prove: it authenticates the hub at the handshake and does not bind
  the connection, so it holds against an impostor that cannot reach the
  hub (the `ssh -R` case); where one can, use `wss://`. Over `ws://`
  the upgrade must carry no reusable credential.
- Added: `remote.Handler.Bounds`, the bounds a handler was made with
  (`remote.Bounds`: sessions, sessions per principal, processes,
  transfers, write, Exec output and listing bounds), beside `Lease`.
- Added: `tunnel.ReservedStreams` (`MaxStreams / 4`), the streams a
  tunnel keeps for the requests answered at once.
- Changed (breaking): `tunnel.Serve` enforces the stream arithmetic
  its guarantee rests on (no unread output stops a renewal, a wait or
  a start): it refuses remote bounds, given through
  `WithHandlerOptions`, that would let the server hold more than
  `MaxStreams − ReservedStreams` streams open (the sessions its one
  principal may have × their processes × 4, plus the transfers), where before it served them and gave the
  guarantee up. One bound is raised by lowering another. `MaxStreams`
  and the windows are not raised to fit instead: the hub's windows are
  its own, and assume the workspace end allows `MaxStreams` streams.
- Changed: `remote` keeps what a process and a session hold within its
  bounds whatever the client sends. A process being closed counts
  against `WithMaxProcesses` until its streams have all ended, and a
  session being closed or lapsed against `WithMaxSessions` and
  `WithMaxSessionsPerPrincipal` until it has ended, its closes in
  flight with it. A closed process's streams are cut, read or not: its
  input's as the close begins, its output's once it has exited, and
  its standard error's, sent to its end first, a grace after that. One
  wait is served for a process at a time: another while one waits is
  refused (`invalid`), and a client asks again, as `remote.Client`
  does. A program that wraps the handler's `ResponseWriter` gives the
  wrapper an `Unwrap`, as `http.ResponseController` asks.

## v0.0.7 - 2026-10-26

- Added: `remote` and `tunnel` carry a workspace's offered MCP servers
  (an `agentworkspace.ServerProvider`, such as an `Offering`). A new
  scope, `remote.ScopeServers` (`servers`), lists them
  (`GET /v1/servers`, in the served order) and starts one by name
  (`POST /v1/sessions/{s}/servers/{name}/start`, with a client-chosen
  key, an optional standard error stream, and lost-reply cleanup by the
  key, as a command's start has); the server is a process of the
  session, served by the process routes, counted by `WithMaxProcesses`,
  and ended by its lease, `Client.Close` and `Handler.Close`. The served
  workspace's `StartServer` starts it, so an `Offering`'s `OutputFilter`
  runs on the serving side and its secrets never cross the wire. `Dial`
  returns a `*remote.ServerClient` (an `agentworkspace.ServerProvider`)
  when the served workspace offers servers and the principal holds
  `servers`, and a `*remote.StarterServerClient` when it may start
  commands too; a type assertion to `Starter` or `ServerProvider` tells
  the truth in every combination. A name not offered is `agentworkspace.ErrNoServer`
  on the client (the wire code `no_server`). `servers` and `exec` imply
  neither the other, and `servers` needs no `read`: the info route
  answers it, so a principal holding `servers` alone dials, and its
  client lists and starts the servers, reads no file (its `FS`,
  `WriteFile` and `Remove` are `ErrForbidden`), runs no command, and is
  told the root's last element alone, not the host's path. A server
  that holds secrets is offered safely only to a principal holding
  `servers` alone: `exec` exposes its environment through `/proc`, and
  `write` can change its code, config or `PATH` in the workspace to
  print the secret past any filter. `tunnel.WithScopes` takes `remote.ScopeServers`; its stream
  arithmetic is unchanged, a server being one of its session's
  processes. `workspacetest.RunServerProvider` (`ServerProvider`) is
  the conformance table every `ServerProvider` runs: the list, the
  pipes, the workspace a server runs in, `ErrNoServer`, the lifetimes,
  standard error, and secrets kept out of the output; an `Offering` over
  `Local`, over `mcpworkspace`'s connection, over `remote` and over
  `tunnel` run it. A test in `mcpworkspace` holds one MCP server to one
  interface (the same whole `initialize` result, `tools/list` and
  `tools/call`), offered and as a command, here, over `mcpworkspace` and
  over `remote`.
- Added: `agentworkspace.ErrOutputFilter`, which every `OutputFilter`
  failure wraps (no reader, a panic in the call or a read). `remote`
  and `mcpworkspace` send its words alone for a server's start that
  failed so, never the panic's value, which may hold a secret.
- Changed: `remote`'s session routes take `exec` or `servers`, either
  one, where they took `exec`, and a process's routes take the scope it
  was started under: a command's start is `exec`'s, a server's
  `servers'`, and a principal holding the one is refused
  (`ErrForbidden`) a process the other started. A session is still its
  principal's: its close, or its lapse, ends every process in it,
  whichever scope started each. The info route answers `read` or
  `servers`, and its `start` and `servers` flags each say what the asking
  principal may start: `start` is now false for a principal without
  `exec`. A principal's Name owns its sessions and should carry one set
  of scopes: given several, any of them renews and closes the Name's
  sessions.
- Changed: `WithInsecureNoAuth`'s principal now holds `servers` too,
  and a principal holding `exec` and `servers` over a served
  `ServerProvider` (an `Offering`, say) gets a
  `*remote.StarterServerClient` from `Dial`, where v0.0.6 gave a
  `*remote.StarterClient`. Assert the interfaces
  (`agentworkspace.Starter`, `agentworkspace.ServerProvider`), not the
  concrete types.
- Changed: `mcpworkspace.StartServer` refuses a name
  `agentworkspace.ValidServerName` refuses with an error that is
  `agentworkspace.ErrNoServer`, as `Offering` and `remote` do, and
  `servers.start` answers such a name with `wire.CodeNoServer`.

## v0.0.6 - 2026-10-25

- Added: package `workspacetest`, in the root module and on the
  standard library alone: the conformance tables every backend runs,
  exported so a backend in a nested module runs them from its own
  tests. `Run` takes `Backend`s (confinement, FIFOs, `Env`, `Exec`,
  names that are not valid paths), `RunStarter` takes `Starter`s (the
  pipes, the environment, the lifetimes, the refusals), and `Confined`
  lays out a workspace beside a secret. The root's backends and
  `remote` run them; the tables moved out of the root's tests
  unchanged.

- Added: `remote.WithMaxTransfers` and `remote.DefaultMaxTransfers`
  (256): a handler serves at most that many Execs and reads and writes
  of a file's content at once, one past it `ErrLimit`; a session's own
  routes are not counted. `Handler.Lease` says the lease a handler
  keeps.
- Added: nested module `tunnel`
  (`github.com/ChristopherDavenport/agentworkspace/tunnel`, on
  `github.com/coder/websocket` v1.8.15), released with the root: a
  workspace behind NAT or a firewall served to a server through a
  WebSocket its host dials out, carrying remote's wire unchanged over
  HTTP/2 without TLS (h2c) on the WebSocket's bytes. `Serve` is the
  workspace end, the HTTP/2 server: it dials `wss://` (`ws://` to a
  loopback host alone), serves one `remote.Handler` across every
  reconnect, so sessions and processes outlive a drop shorter than the
  lease, redials with jittered, capped backoff (`WithRedial`,
  `DefaultRedialMin`, `DefaultRedialMax`), and closes the handler, and
  every process, when its context ends; `WithScopes` (required) is what
  the server may do, `WithHTTPClient` and `WithHeader` carry the
  application's credentials, and `WithHandlerOptions` passes remote's.
  It follows no redirect of the upgrade, whatever the application's
  client allows, and once connected tries a refused upgrade again
  within the lease. `DefaultSessions`, `DefaultProcesses` and
  `DefaultTransfers` are its bounds for remote's, which with
  `StreamWindow` and `ConnWindow` (all streams' windows) keep unread
  output and open streams from starving a renewal.
  `Hub` is the server end, an `http.Handler`: `NewHub`, `WithEnrollment`
  (`Enrollment`, the application's authentication, asked before the
  101; without one every upgrade is refused, and any with an `Origin`;
  `ErrTryLater` is a 503 the host dials again on),
  `WithMaxWorkspaces` (`DefaultMaxWorkspaces`), `Workspace`, which is
  `remote.Dial` over the connection and waits for a reconnect bounded
  by each request's context, `Connected`, `Close`, `ValidName` and
  `MaxNameBytes`; a second connection for a name replaces the first
  once it has answered over HTTP/2.
  Both ends take `WithMaxMessageBytes` (`DefaultMaxMessageBytes`),
  `WithPing` (HTTP/2 pings, `DefaultPingInterval`,
  `DefaultPingTimeout`) and `WithLogger`; `MaxStreams`, `StreamWindow`,
  `ConnWindow` and `HandshakeTimeout` bound the rest. `ErrNotConnected`
  and `ErrClosed` are its errors. Offered MCP servers are not carried.
- Removed: `remote.BearerTokens` and `remote.WithBearerToken`. The
  library ships no authentication: it is the capability layer, and the
  application supplies authentication through the hook
  (`WithAuthenticator`, which names a request's `Principal` and its
  scopes) and its own HTTP client (`WithHTTPClient`, which carries the
  credentials). `Scope`, `Principal`, `WithInsecureNoAuth`, failing
  closed without an authenticator and the browser checks are kept. A
  base URL with userinfo is still refused.

- Fixed: `remote.Handler.Close` returns only once a session that was
  ending as it was called (one that lapsed, or that its client closed)
  has ended with its processes; it used to miss those, which had left
  the table first.

## v0.0.5 - 2026-10-25

- Added: package `remote`, in the root module and on the standard
  library alone: a whole `Workspace` served over HTTP (`NewHandler`,
  a `*Handler` the program mounts, with `Close`) and one at the other
  end (`Dial`, which returns a `Workspace`: a `*Client`, or a
  `*StarterClient` when the served workspace is a `Starter` and the
  principal holds `exec`; `Served` is the served workspace's own
  `Descriptor`, and `Descriptor` is `KindRemote` with the base URL as
  its `Ref`). Its `FS` is an `fs.StatFS` and `fs.ReadDirFS`, and an
  `fs.ReadLinkFS` when the served one is; `Open` never blocks, and a
  regular file's content is streamed. `Exec` streams `Command.Stream`
  as NDJSON frames under the request's context; a started process's
  pipes are streams, its wait a long poll, its signals sent by name.
  Authentication fails closed: `Scope` (`read`, `write`, `exec`, never
  implied), `Principal`, `Authenticator`, `BearerTokens` (constant
  time), `WithAuthenticator`, `WithInsecureNoAuth`, `WithBearerToken`,
  `WithHTTPClient`, `WithTimeout`, and `PrincipalFrom`. Processes live
  in a session the client opens and renews on a lease
  (`WithLease`); its lapse, `Client.Close` and `Handler.Close` end
  them. The bounds: `MaxRequestBytes`, `MaxErrorBytes`, `StderrBytes`,
  `MaxReplyBytes`, and `DefaultLease`, `DefaultMaxSessions`,
  `DefaultMaxProcesses`, `DefaultMaxWriteBytes` and
  `DefaultMaxDirEntries` with their options; over one is `ErrLimit`.
  `ErrOutside`, `fs.ErrNotExist`, `fs.ErrExist`, `fs.ErrPermission`,
  `fs.ErrInvalid`, `errors.ErrUnsupported`, `os.ErrProcessDone` and
  `fs.ErrClosed` cross the wire as codes, so `errors.Is` holds on the
  client; `ErrUnauthenticated`, `ErrForbidden`, `ErrNoSession` and
  `ErrNoProcess` are its own.
- Added: `remote` refuses, in every handler, a browser page's
  request: one carrying an `Origin`, or a `Sec-Fetch-Site` other than
  `same-origin` or `none`, and a body of another type than its route's
  (`application/json`, or `application/octet-stream` for a file's
  content and a process's input; 415). `WithInsecureNoAuth` answers
  only a loopback `Host` (localhost, 127.0.0.0/8, ::1), so DNS
  rebinding is refused. A principal with an empty `Name`, which keeps
  sessions apart, is unauthenticated. `Handler.Close` returns only once
  every `Exec` and every process being closed has ended. A session is
  opened at the first `Start`, not at `Dial`, and one principal holds
  at most `DefaultMaxSessionsPerPrincipal` (8,
  `WithMaxSessionsPerPrincipal`). A client that goes a whole lease
  without a renewal loses the session: its processes' `Wait` returns
  -1 and `ErrNoSession`, their pipes fail with it, and the next
  `Start` opens another. An `Exec` without a `Stream` gives back at
  most `DefaultMaxExecOutputBytes` (16 MiB, `WithMaxExecOutputBytes`)
  of each stream, told in `/v1/info`, and is `ErrLimit` past it, the
  command having run; data frames are at most 32 KiB and the client
  bounds every frame by the server's bounds. `WriteFile` passes the
  permission bits alone, never setuid, setgid or sticky. A start
  carries a key the client chose, which names the process: a start
  sent again is the same process, and one whose reply was lost is
  closed by its key. A blocked `Command.Stream` holds up neither
  `Wait` nor `Close`. A listing reads one entry past its bound and no
  more. A timeout a `time.Duration` cannot hold is refused. An
  unmapped errno is sent as its words alone, and another error with
  the served root and other paths' directories cut from it.
- Added (tests): the confinement, FIFO, `Exec`, name and `Start`
  tables run on every backend, `remote` over `Local` among them,
  which joins from package `agentworkspace_test` (`AddBackend`,
  `AddStarter`).

## v0.0.4 - 2026-10-25

- Added: an offered server's `Secrets`, the variables of its
  `Command.Env` whose values are secrets (each a variable's name its
  Env sets exactly once; `Offer` refuses anything else and copies the
  list), and `Offer`'s options (`OfferOption`), one of them
  `WithOutputFilter`: an `OutputFilter` that the `Offering` reads such
  a server's standard output and standard error through, told the
  server's name and the secrets' values, its standard error written by
  the time `Wait` or `Close` returns. Shaped for agentredact's
  `secrets` module (`secrets.New(values).Reader(r, nil)`), which the
  root does not import. `Offer` fails closed: a server naming secrets
  without a filter is refused, and so is an empty secret; a nil option
  is skipped. Each filter call gets its own copy of the values; a
  filter that gives no reader or panics fails the start (the server
  ended), and one that panics reading standard output fails that read
  and every later one. Standard error is never forwarded in part: the
  workspace's writes never wait on the filter, and when it cannot be
  filtered whole and in order (more than a megabyte behind, the lag
  reaching about twice that; still held a grace, Local's, after the
  server ends; the filter failing) it is cut for the rest of the
  server's life, after one notice line of this package's own. A secret
  holding a newline is not found raw by a line-based filter. A
  backstop: it covers the offered servers' own output,
  not what the embedded `Starter` runs, so a workspace that also runs a
  client's commands as the same user lets the client read a server's
  environment; offer secret-holding servers from one that runs nothing
  else for the client (#8).

## v0.0.3 - 2026-10-25

- Added: `ServerProvider`, a workspace that offers MCP servers of its
  own: `Servers` lists them (`Server`: a name, as `ValidServerName`
  holds it, and a description) and `StartServer` starts one by name as
  a `Process` with `Start`'s lifetime; a name not offered is
  `ErrNoServer`. `Offer` makes one from a `Starter` and a command per
  server (`OfferedServer`, `Offering`), which copies the commands and
  refuses a nil workspace. `Local` offers none.
- Added (mcpworkspace): `CommandTransport` and `ServerTransport`, MCP
  transports to a stdio server started in a workspace, from a command
  or by the name the workspace offers it under, each `Connect` starting
  a new one (from dax's `startTransport`). The server methods
  `agentworkspace/servers.list` and `servers.start`, which
  `Processes.Register` answers when its workspace is a
  `ServerProvider`, a started server being a process of the session's;
  on the client half `ListServers`, `StartServer` and `Servers` (the
  workspace at the other end as a `ServerProvider`), with
  `ServersParams`, `ServersResult` and `ServerStartParams`, which
  `RegisterClient` now registers too. A server that does not answer
  the methods offers none.
- Added (wire): `ServersPrefix`, `MethodServersList`,
  `MethodServersStart`, `ServerMethods`, `ServerInfo`, `ServerList`,
  `ServerStartArgs` and `CodeNoServer`, the JSON-RPC error code of a
  name not offered.

## v0.0.2 - 2026-10-25

- Added: `mcpworkspace`, a nested module
  (`github.com/ChristopherDavenport/agentworkspace/mcpworkspace`), a
  workspace's processes and files over an MCP connection, from dax's
  executor (`internal/executor`'s process methods and workspace files),
  so that a program other than dax can run its tools in a sandbox and
  start MCP servers there. The server half: `ServeFiles` (the files,
  read-only, under `agentworkspace:///{op}{?path}`) and `Processes`
  (`NewProcesses`, `Register`, `End`, `Close`: the process methods for
  a `Starter`, each MCP session's processes apart and ended with it).
  The client half: `RegisterClient`, `Start` over a `Conn` (the
  session, the server's bounds, the connection's end, which is
  required and ends this side's requests before the session closes,
  and how a lost one is reported), `ProcessID`, and `NewFS` over a `Source`
  (`SessionSource`, `WithTimeout`, `WithName`). The parameter types
  for calling a method directly (`StartParams` and the rest).
- Added: `mcpworkspace/wire`, the protocol in the standard library
  alone: the method names (`agentworkspace/process.start`, `write`,
  `read`, `closeStdin`, `signal`, `wait`, `close`), `FilesURITemplate`,
  the file ops (`Ops()`) and error kinds, the JSON shapes, `Bounds`,
  `DefaultBounds()` and the constants, the signal names (`SignalOf`,
  `SignalName`), `Methods()`, `FileURI` and `ParseFileURI`; the tables
  a server checks against are copies, so an importer cannot change
  them. Changed from dax's: the names are
  `agentworkspace/process.*` and `agentworkspace:///`, not
  `dax/process.*` and `dax-workspace:///`.
- Changed: the root and `mcpworkspace` are released together, at one
  version from one commit (`make release` tags `vX.Y.Z` and
  `mcpworkspace/vX.Y.Z`); `make replaces` and `make extracted` are
  new, and CI builds the nested module extracted.

## v0.0.1 - 2026-10-09

- Initial version, from dax's `workspace` package as it stood on dax's
  main, renamed to `agentworkspace`: the `Workspace` interface (`Root`,
  `FS` with `fs.ReadLinkFS`, `WriteFile`, `Remove`, `Env`, `Exec`,
  `Descriptor`, `Close`), `Command`, `Output`, `Descriptor`, the
  `Kind*` constants, `ErrOutside`, `Read`, and `Local` over an
  `os.Root`.
- Added: `Starter`, `Process` and `Start`, for a process that outlives
  one call, with pipes for its input and output: what an MCP stdio
  server needs to run in the workspace. `Starter` is optional; `Start`
  on a workspace that is not one is `errors.ErrUnsupported`. `Local`
  starts each process in a group of its own and ends the group on
  `Process.Close` (input closed first, then SIGTERM, then SIGKILL), on
  the context's end, on `Command.Timeout`, on the workspace's `Close`,
  and, for what the process left running, when it exits.
- Changed from dax's package: a `Command.Dir` is checked through the
  root, so a `Dir` that leads out through a link is `ErrOutside`, as a
  name that climbs out already was, and a `Dir` that is not a
  directory is an error before anything starts; every FS method and
  `WriteFile` and `Remove` refuse a name that is not `fs.ValidPath`:
  one that is absolute or climbs out is `ErrOutside` everywhere (dax's
  `Open` answered `fs.ErrInvalid` and its `Stat` `ErrOutside`), and
  any other (`a/../b`) is `fs.ErrInvalid` (dax's `Stat`, `WriteFile`
  and the rest accepted it); `Local.Close` ends the processes `Start`
  started.
