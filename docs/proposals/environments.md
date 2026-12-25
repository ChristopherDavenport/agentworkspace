# Proposal: environments, protected sets, language servers and peer places

Status: proposal, nothing built. Written against v0.0.19.

## The problem

A place today is one container made from one location (`MakeRequest`,
`maker.go`). Four things do not fit in it:

1. Work that needs a running dependency, such as a database, beside the
   code, still with no route to the internet.
2. Tests the agent may run but not change (or, the inverse, source it may
   read but not change while it writes tests), with a result that cannot
   be bent from inside the place.
3. What a language server knows, given to the model without filling its
   context with intermediate states.
4. A peer or sub-agent working in a place of its own, or in a directory
   of its own within the shared one.

## The rule this keeps

The harness maps items to items, and only a tool call makes something
run. So every part below reaches the model as a tool and its result, or
as an event item under the trigger of the tool or place that produced
it. Nothing is injected at a second level: diagnostics after a write
are an event of the language server a tool started, recorded as an item
like any other.

## One unit: the environment

All four are the same operation: make a place from a spec, optionally
derived from a snapshot of another place. The unit the `Maker` makes
grows from a container to an environment:

| Part | Today | Proposed |
| --- | --- | --- |
| box | the one container | unchanged |
| network | `none` or `allow` with hosts | the same, plus an internal network the box shares with its services |
| services | none | containers beside the box, from a compose file |
| ecosystems | names | unchanged; the implementations move to `agentecosystem` |
| protected set | none | paths the place refuses to write |
| origin | a location, or `From` to resume a branch | also a snapshot of another place (`Derive`) |

Proposed additions to `MakeRequest` (every field still serialises, since
the request crosses MCP):

```go
Services  *ServiceSpec  // a compose file, read and checked by the maker
Protected []Protect     // what the place refuses to write
Derive    *DeriveFrom   // a place and a snapshot of it, in place of Location
```

`Workdir` is already there and is what a peer's working directory uses.

`Derive` makes a place from another place as it stands, uncommitted
work included, since that is what a test run and a peer both need.

- **A snapshot is a commit no branch holds.** In the source place, for
  each repository, the maker writes the working tree (tracked changes
  and untracked files that are not ignored) to a tree through an index
  of its own and commits it under a ref of the maker's. The agent's
  index, branch and stash are not touched.
- **It crosses as work does, through the host.** The snapshot is packed
  in the source place and unbundled on the host into a quarantine whose
  alternates name the person's objects alone, with the checks `Return`
  makes (`docs/checkout.md`, "Host") and an object check run in the
  quarantine itself, since nothing is fetched onward into the person's
  repository to make one. The derived place is cloned from that
  quarantine. It never reads the source place's object directory:
  a place can write its own objects, and git does not check an object's
  hash on an ordinary read, so alternates onto a place's objects would
  let it forge any file, a protected one included. Host git still runs
  only where it does today. Nothing lands in the person's repository:
  a snapshot's refs stay in the maker's state.
- **Symbolic links.** A snapshot may hold links. Before anything is
  laid over a derived tree (part 2), a path whose parent is a link is
  replaced by a real directory, so an overlay cannot be sent elsewhere.
- **What is not carried:** ignored files (build output, vendored
  dependency trees) and files outside the repositories. A run that
  needs an ignored file (generated code, a fixture) fails in a derived
  place where it passes in place, and the result of a run says which
  ignored paths were left behind. A plan may name such paths to be
  carried: they are copied through the host under `fetch`'s rules for
  files coming back (an `os.Root`, no links, a size limit), and a
  carried path inside a protected glob, a must-stay-absent path or a
  cache is refused.
- **Caches are the maker's, never the source place's.** A dependency
  cache is the host's copy, read-only, with what the maker's own fetches
  brought; the source place's writable layer over it is not carried. A
  build cache is a fresh overlay for each run, thrown away after it,
  over a baseline cache only the maker writes: for each pin, the maker
  builds what builds at the pin, in a place of its own, the first time
  a place is derived from it. A place can write its own caches, so
  anything derived from them would run what the place planted there.
  A clone peer's place starts from the same baseline; without one (an
  ecosystem with no build step it can name) it starts cold.
- **A plan is run in two steps.** The maker runs a plan (a command, its
  directory and environment, in a derived place) as a build step and
  then a run step. The tests execute in the run step (the build step
  may already run project code: `docs/derive.md`, "What this gives"),
  and there the build cache is a fresh, empty, writable one that no build
  reads afterwards (tests that call the compiler themselves need one).
  Otherwise a test
  process could write the cache while other packages were still being
  built from it, and plant the result of a package it has no file in.
  A plan that cannot be split says so, and its result says the run was
  not split. For Go the build step compiles each package's test binary
  and the run step runs each in its package's directory; whether one
  command builds every package that compiles when another fails, or
  each must be built alone, is part of stage 2's measurement. A runner
  with no build step (pytest, jest) runs with its caches off and
  compiled leftovers on the must-stay-absent list.
- **Cost.** A derived place that compiled from cold on every run would
  not be used. Measured for Go ("What was measured", below): about 3.5
  seconds over a warm cache, against 20 cold and 1 in place. That
  measurement used the source place's cache and its objects, which this
  design now refuses; it is to be taken again, over a baseline cache, a
  host quarantine and a split run, as the first work of stage 2.
- **A cap.** A maker has a limit on the environments it holds at once
  (peers' places, runs of checks, their services). Past it a `Make` is
  refused with the reason, and a background check waits its turn.

`Derive` is what the definitive run (part 2) and a peer's clone (part 4)
are built on, so it is built first.

## Which places each part applies to

Everything above is the maker's, so it holds where the harness made the
place. A local directory and a remote workspace are places too, with
what their own space gives, and each part says what it is there:

| Part | Made place (container) | Local directory | Remote workspace |
| --- | --- | --- | --- |
| services | from the compose file | not started; the person's own, if any | what the serving side offers |
| protected set | refused writes and the definitive run | refused writes by the file tools only; stated as not definitive | as the serving side's place |
| checks | in place, or definitive | in place only | as the serving side's place |
| language servers | in the box | on the host | on the serving side |
| peer `clone` | a derived environment | refused: there is no maker | as the serving side's place |
| peer `workdir` | yes | yes | yes |

- **A project's commands need consent outside a made place.** In a box,
  a command named by `workspace.md` runs inside the isolation the
  person already chose. In a local directory the same line is a command
  on the person's machine, from a file that arrived with a clone. So
  there a project's commands (a check, a language server, an offered
  tool) run only after the person has agreed to that file, by its
  content: a changed file asks again. Shipped and program ecosystems
  need no asking, as they are the program's.
- **The place statement says which column it is in,** so the model is
  not told a result is definitive when it is not.

## Part 1: services from a compose file

The person keeps one file they already have. The maker reads it; `docker
compose` never runs, so compose's own behaviour cannot get past the
check.

- **Closed list.** Every key is honoured, overridden or refused. A key
  the maker does not know is refused, so a compose feature added later
  arrives refused, not unaccounted for. `Make` fails with every refusal
  joined, naming service and key.
- **Honoured:** `image` (by tag or digest), `environment` with a value
  given in the file, `command`, `entrypoint`, `healthcheck`,
  `depends_on`, `user`, `working_dir`, `tmpfs` and named `volumes` with
  no options (each made by the maker for the environment, labelled,
  size-capped and removed with it), resource limits (capped by the
  maker's `MaxLimits`), `expose`.
- **Overridden:** `networks` and `network_mode` (the environment's
  internal network replaces them; service names resolve on it),
  `restart` (the maker's), `container_name` and `labels` (the maker's,
  so `Sweep` finds them), runtime (the box's).
- **Refused:** `ports`, host bind mounts and any mount of the docker
  socket, `volumes_from`, a top-level volume with `driver`,
  `driver_opts`, `external` or `name`, `privileged`, `cap_add`,
  `devices`, `blkio_config`, `pid`, `ipc`, `userns_mode`, `security_opt`,
  `sysctls`, `extra_hosts`, `dns` and its kin, `links`, `external_links`,
  `logging`, `platform`, `pull_policy`, `provider`, `models`, `develop`,
  `build`, `extends`, `include`, `env_file`, `secrets` and `configs`
  from host files, `profiles`, a top-level `networks` entry that is
  external or has a driver, an `environment` name with no value (which
  would pass the host's), and interpolation from the host's
  environment. The list is illustrative: the rule is the closed list of
  what is honoured.
- **Anonymous volumes** an image declares are given by the maker as
  labelled, capped volumes of the environment, so `Sweep` finds them.
- **The box is not a service.** The maker adds it to the network. A
  compose service may not take its name.
- **Images** are pulled on the host by the maker before the network is
  made, as `fetch` brings dependencies: the pull is the only step with a
  route out, and the services start without one. Which registries may
  be pulled from is the program's allow-list, and a pull is made
  without the person's registry credentials unless the program names a
  credential for that registry: project text must not be able to pull a
  private image by naming it.
- **Two networks, not one.** The services share an internal network
  with the box. An `allow` network's egress proxy is on a network of
  the box's alone, so no service reaches it.
- **Lifetime.** Services start before `Make` returns (waiting on health
  checks, bounded), and end with the place: `Return`, `Abandon`, `Sweep`
  and a persistent place's rules cover them as they cover the box.
- **What the model sees.** The place statement gains `services` (name,
  address, state). Three maker operations beside `Fetch`, offered only
  where the harness made the place: logs (bounded), restart, and reset
  (the service's volumes are made anew). A service that ends by itself
  is an event item under the place's trigger.
- **`build`** is refused at first because it runs a Dockerfile with a
  route out on the host. A later stage may build inside a fetch runner.

- **Services never have a route out.** An `allow` network's hosts are
  the box's alone.

Open, to verify with real docker tests: gVisor and Kata behaviour of the
internal network with several containers, and that docker's own name
service forwards nothing outward from an internal network.

## Part 2: protected sets and the definitive run

A protected set is a parameter of the place, not a kind of place:

| Set | The agent | Use |
| --- | --- | --- |
| tests | changes source, adds test files, cannot change the original tests or the test runner's own files | implement against given tests |
| source | changes and adds tests, cannot change source | write tests for given code |
| none | changes anything | today |

- **What is in a set** is per ecosystem and lives in `agentecosystem`:
  globs for test files, for the test runner's own files (`conftest.py`,
  `pytest.ini`, a jest config file, test fixtures), and for source. A
  set is those globs resolved against a pinned commit, plus any paths
  the person adds.
- **Manifests are not protected.** An implementation may need a
  dependency, so `go.mod`, `package.json`, `Cargo.toml` and a `Makefile`
  stay writable, though each can bend a run (a `replace` line, a test
  script, a runner key inside the manifest). Two things answer that. A
  check's command comes from the pinned `workspace.md` or the
  ecosystem, never from a script the manifest names, where the
  ecosystem allows it. And a definitive run's result lists every file
  outside the source globs that differs from the pinned commit, so what
  could have bent the run is in front of whoever reads the result. A
  manifest changes with every dependency, so that list is a pointer for
  a reader, not a guard; the guards are the points below. The person
  may add a manifest to the set where no dependency is expected.
- **In the working place** a write to a protected path is refused with
  an error that names the set, by the place's write tools and, for a
  container, by read-only mounts where the layout allows. This is a
  signal to the model, not the guarantee: a shell can still reach files
  a mount does not cover.
- **The pin.** A place has one pinned commit for each repository: the
  commit `Make` cloned it at, recorded in the place's state. A resumed
  place (`From`) and a derived place keep the pin of the place they
  come from, never a commit an agent made. The person may name another.
  Where the place is the person's own directory, the pin is a snapshot
  of their tree taken by `Make`, so test edits they had not committed
  are protected and are what the overlay restores. That tree may hold
  what an earlier agent wrote there; the pin is the person's word for
  it only because it is their directory.
- **The list of protected tests is read, not run.** In the main case
  the pinned tests name code that does not exist yet: the package does
  not compile and the runner cannot list anything. So each ecosystem
  finds the tests in the protected files by reading them (a Go test
  function, a pytest function or method, a jest `test` call), without
  running project code. A protected file whose tests cannot be told
  apart that way is required as a file: its package or module must
  report and exit zero, and a run that reports nothing for it fails.
- **The guarantee is the run.** A `test` maker operation derives a
  throwaway place from a snapshot of the working place, lays the
  protected paths from the pin over it, and runs the check there with
  no network, over the pin's baseline cache, in two steps. What the working place did to a
  protected path, to its own caches or to its objects is not in that
  run. When a set is in force this run is the result that counts; with
  no set, checks run in place as now.
- **New test files run apart.** With tests protected, the agent may add
  test files. The definitive run is made twice, each over a fresh cache
  overlay, so a check costs two runs: once without any file the agent added inside a test glob, which
  is the result for the protected tests, and once with them, which is
  the result for the agent's own. A new file beside protected tests can
  otherwise take the package's entry point (`TestMain`, a `conftest.py`)
  and decide what the protected tests do.
- **Runner files that must stay absent.** A set also names files whose
  appearance changes a run (`go.work`, `vendor/`, a runner's config file
  where there was none). One present in the snapshot and absent at the
  pin is left out of the derived tree and named in the result.
- **The runner's configuration comes from the pin.** Where a runner
  reads options from a manifest (`pyproject.toml`, `setup.cfg`,
  `package.json`), the ecosystem's command gives it the pinned
  configuration explicitly and tells it to read no other. An ecosystem
  that cannot do so says it in the result of every definitive run.
  Files that transform the tests before they run (a compiler or
  bundler configuration) are runner files and protected, and a runner
  is told to load nothing it was not given (no plugins found by being
  installed, no configuration found by walking up from the source).
- **A table of bends.** These are each ecosystem's to get right and
  easy to get wrong, so `agentecosystem`' conformance table gains the
  known ways of bending a run (an entry point added beside the tests,
  options in a manifest, a must-stay-absent file, a plugin, a planted
  cache entry, a linked directory), and every ecosystem defeats each or
  declares that it does not, which the result of its runs repeats.
- **What counts as passing.** Every test in the protected list must be
  reported as passed, and each package's process must exit zero. A
  listed test the run does not report is a failure, so a run in which
  no test ran does not pass. Output over the size limit fails the run.
- **What the run does not guarantee.** In the tests-protected case the
  agent's source runs in the same process as the tests, so source
  written to deceive (an initialiser that prints passes and exits) can
  defeat any reader of that process's output. The run guarantees that
  the tests, the runner, its configuration, the caches and the
  environment are the person's; it does not make hostile source honest.
  Whoever needs that keeps tests the agent never sees and runs them
  elsewhere. This limit is stated in the place statement's terms.
- **The result** is read into one bounded shape: counts, each failure
  with its name, location and clipped output, the files outside the
  source globs that differ from the pin, and anything left out or left
  behind. Passing tests are counted, not listed.
- **Where a reader runs.** The maker runs the command and hands back its
  exit status and its whole output, as a file under a size limit, not
  clipped. The reader is `agentecosystem` code that the serving program
  (workspace-mcp) runs on that file, outside the place: it parses
  untrusted bytes and runs nothing. So the maker knows no reader and
  `checkout` imports nothing new.

- **Services are an option of the check.** A check says which of the
  compose file's services it needs, by name, and the default is none: a
  run with none starts no service and is quicker. A definitive run that
  names services gets its own, made anew from the same compose file, so
  no state from the working place's services is in it. The call may
  also turn them off for one run of a check that names them, and the
  result says that it ran without them.
- **A check may run in the background,** as a task: the call returns
  its handle, and the result arrives as the call's late output.

## Part 3: language servers

- **Where it runs.** Inside the place, started through `Starter`: a
  language server runs project code (build scripts, procedural macros).
  The client, in `agentecosystem`, speaks to it over the process's pipes.
- **Starting one is running a command.** A server is started by the
  program's policy as any command in the place is, whoever ships its
  configuration: a shipped server builds and runs the project's code as
  surely as a project's own does. In a local directory that means the
  first start asks, or is allowed by a rule, like the build it stands
  for, and a query or a write never starts one silently. Until one is
  running, the query tools say that it is not and why.
- **Queries are tools:** definition, references, hover, document and
  workspace symbols, rename, and diagnostics for a file or the place.
  Results are locations and clipped text, bounded.
- **Diagnostics are an event, not a wait in a call.** A language server
  is a watched source (`Agent.Watch`), so what it reports is recorded as
  `agenttool:event` items under the source's trigger, with no tool call
  behind each. An event holds, for each file whose diagnostics changed
  since the last event, that file's whole current list, bounded: so the
  latest event that names a file is the truth about it, and nothing has
  to be rebuilt from changes. A change that moves no diagnostic makes
  no event.
- **First: delivered when the model would stop.** agentturn (v0.0.56)
  takes a source's events at a run's start and when the model answers
  with no calls, where they keep the run going; after a round that made
  calls it takes steered input only. So with nothing added there, the
  model works through its rounds and, at the point it believes it is
  done, is given the diagnostics its changes left, once, and goes on if
  there are any. Every state the server published along the way is
  never sent. While it works, the diagnostics tool is there to ask.
- **Kept as the return point: delivery at each round's end.** If runs
  show the model building on broken code for many rounds, or seldom
  asking, the next step is one addition to agentturn: a source may ask
  that its events be taken with the steered input, after the outputs
  of a round that changed files. Ten edits in one response would still
  cost one event. What to measure to decide: rounds between a
  diagnostic appearing and the model acting on it, and the extra rounds
  a run takes after its first would-be end. `BeforeTurn` could append
  items at a round's end today, but as hook input, not as the server's
  event, which is the second level this proposal avoids.
- **Settled is a version for the files the client has open.** The
  client opens every file a change touched and sends each change with a
  version; a server's diagnostics for an open file name the version
  they are for, so an event for those files is made when a publish for
  that version or a later one has come (a server answers a burst of
  changes once, for the last). Measured on gopls, below.
- **Files the changes did not touch have no such signal.** A change
  that breaks a file nobody opened is published with no version and
  later (about a second on gopls, for a three-file module), and nothing
  marks it as the last. They are gathered over a short quiet period, so
  one change does not become several events. Delivery when the model
  would stop makes this easy: by then a server has had the whole run to
  catch up. agentturn's last drain takes what is queued and does not
  wait (`drainLast`, `agent.go`), so a publish that comes after the
  model's final answer waits for the next input. That is accepted for
  the first stage: the model's answer takes longer to write than the
  second a server needed here. Waiting at the last drain is part of the
  return point, with delivery at each round.
- **One event waits, never a queue.** agentturn holds at most eight
  waiting events of a producer and refuses a watched source's ninth,
  and gives the model at most 4 KiB of an event's data (`EventBound`,
  `EventPayloadBytes`, `inbox.go`). A run of many edits would pass both
  before the model stops. So the client, which holds every file's
  current list anyway, keeps the state and numbers each change of it,
  and that number is the event's cursor: an event is everything that
  differs between the state last taken and now, and while one waits,
  later changes are merged into the one made when it is taken. A
  watch resumed from a cursor is answered from that state, so nothing
  is lost when an event is refused. An event is kept under the 4 KiB:
  whole lists for as many files as fit, errors before warnings, then
  the names and counts of the rest, with the diagnostics tool named as
  the way to read them.
- **What bounds it.** Diagnostics that never clear must not keep a run
  going for ever. An event is made only when a file's list changes, so
  a run that ends with errors it was already told of ends. A diagnostic
  that goes and comes back is given again, which takes an edit each
  time, so `MaxTurns` is the bound that holds.
- **Several agents in one place.** A shared place has one server for
  each ecosystem pair, not one for each agent. An event goes to the
  agent whose write or edit changed the file. A change found after a
  command is that agent's only if no other agent's command ran in the
  place meanwhile; otherwise, and for a change no call accounts for,
  it goes to the main agent. The diagnostics tool answers any of them.
- **No event starts a run.** Diagnostics that arrive when no run is
  going (a background build, a peer's work merged) wait for the next
  input and go with it; the source is given no consent to wake the
  model. The record keeps each event; what is sent is the latest per
  file, which is a presentation's job.
- **A command's changes** are found by the place, not declared. After a
  command ends, and when a background process ends, the client asks the
  place which files differ since the last asking: git's own listing of
  changed and untracked files in each repository, run in the place
  (locally, by an exec in a container, by the served command in a
  remote one), compared by content hash with the last listing. Ignored
  and generated files are not in that listing, so a server learns of
  those only by watching for itself. A place
  that cannot run it tells the servers nothing after a command, and the
  place statement says diagnostics follow writes and edits alone.
- **Rename and other edits a server proposes.** A server asked to rename
  a symbol changes nothing itself: it answers with the list of text
  edits, across files, that the rename is. The `rename` tool returns
  that list to the model (each file, each range, the new text, bounded)
  and writes nothing; the model applies it with its own edit calls, so
  every change to a file is a call of the model's, and the round's
  diagnostics event shows what it missed. The same holds for any later
  tool over a server's edits (formatting, a quick fix).
- **Lifetime.** A server starts at the first query or write that wants
  it and ends with the place. One that dies is restarted once, then
  reported in the next result that would have used it.

## Part 4: a peer's place and working directory

Two independent options where a program creates a peer or sub-agent
(dax `peer_create`):

- `place`: `shared` (the default, as today) or `clone`.
- `workdir`: a directory inside the place, relative to its root.

| | shared | clone |
| --- | --- | --- |
| no workdir | today | an environment derived from a snapshot of the parent's |
| workdir | the same place, rooted lower | a derived environment that may carry only that directory |

- **Shared with a workdir is focus, not isolation.** The peer's file
  tools are rooted at the directory and its commands start there, and
  instruction files load down to it (a peer started in one repository of
  a folder of several loads that repository's rules). A shell in a
  shared place still reaches above it, and the peer's place statement
  says so.
- **Clone is isolation.** The peer's work comes back as `Return` brings
  any place's work back: packed, checked on the host, onto a branch the
  host. It does not land in the person's repository: a peer's branch
  stays in the maker's quarantine. A new maker operation brings it from
  there into the parent's running place (the place's own git fetches a
  bundle the host has checked), and nothing else crosses. Merging it is
  git in the parent's place, as any merge is: a conflict is files with
  markers for the parent to resolve, not a state of the tool.
- **Who makes it, and how long it lives.** The program that creates the
  peer asks the maker, through the same server that serves the parent's
  place. A peer's place lives as long as the peer can be spoken to, so a
  conversation continued later finds it; it ends when the peer is
  ended, and at the latest with the parent's place, unbrought work
  being listed to the parent first as discards are. It counts against
  the maker's cap with runs of checks.
- **No wider than the parent.** A derived place's network, limits,
  services, fetch hosts, secrets and protected set are the parent's or
  narrower, checked by the maker, as a child's tools and grants are. It
  keeps the parent's pin.
- **Services** are the peer's own by default, from the same compose
  file, so two peers do not share database state.
- **The record.** The peer's session carries its own place statement and
  the id of the place it was derived from.

Root addition for the shared case: a view of a `Workspace` rooted at a
directory inside it, which keeps every rule of RFC 0001 (a name that
leaves the view is `ErrOutside`, a link out of it included, and a
command's `Dir` is taken inside it) and runs `workspacetest.Run`.

- **The parent does not read a clone peer's place.** While the peer
  works, what the parent knows of it is what the peer says: it talks to
  it as a peer. The files reach the parent as the returned branch.

## A repository for ecosystems: `agentecosystem`

The language work is about 4,200 non-test lines here now (`ecosystem`,
`ecosystemtest`, `fetch`). Parts 2 and 3 would roughly double it and
bring a JSON-RPC client, while this root module imports the standard
library alone.

- **Stays here:** `fetch`, which is place machinery and names no
  language, and the `Ecosystem` contract (`ecosystem/ecosystem.go`), as
  what a place needs to know about a language. `checkout` and
  `container` keep importing only these.
- **Moves to `agentecosystem`:** `FromConfig`, `Detect`, `Shipped` and
  `ecosystems.json`, the conformance table, and everything new: test
  globs, commands and result readers, protected-set globs, the language
  server client and each language's server configuration.
- **Why the contract stays:** `checkout` is in the root module and
  imports `ecosystem`, which imports `fetch` and the root. A contract
  that moved out would have the two repositories import each other.
- **The contract grows in one place only.** An ecosystem is in force
  at a directory, so detection and the place statement's `ecosystems`
  member carry (ecosystem, directory) pairs: `Recognise`, `Detect` and
  the root's member change for that, in stage 3. Checks and language
  servers add no interface here. `agentecosystem` resolves the ecosystems and the
  project files into plain data, and that is what crosses: a check
  reaches the maker as a plan (command, directory, environment,
  protected paths, reader name, services), which serialises as every
  maker type does, and a language server is a `Command` for `Start`.
  This repository learns what a check needs from a place, not what a
  test is.
- **Importers to move:** workspace-mcp (`command/box.go`,
  `offer/serve.go`, `place/observe.go`, `place/statement.go`) and dax
  (`agent/place.go`, `internal/boxplace`), which call `Shipped` and
  `Detect`.

## Several languages, and a project's own tooling

A repository may hold several languages, and may run its tests, checks
and language server its own way. Nothing above may assume one ecosystem
per place or that the shipped ones are the whole list.

- **An ecosystem is in force at a root, not for the place.** Detection
  yields a list of (ecosystem, directory) pairs: a Go module at the top,
  a pnpm package in `web/`, a second Go module in `tools/`. Two
  ecosystems may share a directory. A file belongs to every ecosystem
  whose root is above it and whose globs match it; a test run, a
  protected set and a language server are each resolved per pair, and a
  write's diagnostics come from the servers of the pairs its file
  belongs to. The place statement lists the pairs.
- **Three sources of an ecosystem:** the shipped config in
  `agentecosystem`; the program's own (config or a Go implementation it
  registers), which may set any part; and the project's, in a file in
  the repository, which may set a closed list of parts: checks (command,
  directory, environment, globs, reader name, services, paths to
  carry), language servers (command), the test, runner and source
  globs, the compose file's path, and context. Everything that runs on
  the host or reaches outside is not on that list and a project file
  naming it is refused: caches and their directories, the toolchain
  check, fetch commands and hosts, after-fetch steps, offline
  variables, secrets. So a project may change how its tests run and
  may not change what the maker does.
- **Checks generalise tests.** A test run is one case of a named check: a command, where it runs, the globs it
  protects and a reader for its result. A project declares its own
  (`lint`, `make check`, a code generator's verify step) and each is
  offered through the same operation as `test`, with the same
  definitive run when a protected set is in force. Readers are named
  and shipped (`go-test-json`, `junit`, `tap`, and `exit`, which is the
  exit code and clipped output); a program may register more in Go, a
  project file may only name one.
- **A project's own language server or tool** is a command in the same
  file: started in the place through `Starter`, spoken to by the shipped
  client. A tool that is not a language server but should be the
  model's to call is an MCP server the place offers, which
  `ServerProvider` already carries.
- **Project text never widens the place.** What a project file declares
  runs inside the place, with the place's network and limits, and the
  closed list above is what keeps it there.
- **Which `workspace.md` is read.** The one at the pin, never the
  working tree's, so an agent cannot rewrite the rules it runs under.
  In a mode where the place is the person's own directory, the person's
  file as it stood when the place was made is read and its hash
  recorded. A change the person makes later takes hold when a place is
  next made, and in a local directory asks for consent again. A file
  lower in the tree speaks for checks and servers rooted at or below
  its own directory and for nothing above it. A protected set always
  includes every `workspace.md`.
- **Toolchains.** A pair whose toolchain the image lacks is reported in
  the place statement as recognised and unserved, not dropped, so the
  model and the person see why its checks are not offered.

- **The project file is `workspace.md`,** to a workspace what a compose
  file is to its services: one declaration of the environment a
  directory wants. It is Markdown with front matter, as a skill's is:
  the front matter is what the maker reads (ecosystems, checks,
  servers, the compose file's path), and the body is context for the
  model about working in this place. One file sits at each root it
  speaks for, and a file lower in the tree speaks over one above it for
  its own directory, as instruction files do.

## Everything is offered over MCP

Nothing here is dax's alone. Each part is a library in `agentworkspace`
or `agentecosystem` and is served by workspace-mcp (`serve` for a
directory, `box` for a made place, and the one-call command line for a
host with a shell and no MCP), and dax takes it from there as it takes
the box today. A harness that knows less still gets the part, in a
plainer form. The floor is a tool and its result, which every harness
has; anything better is used only where the client says it can.

| Part | Any MCP client (tools only) | Where the client can do more |
| --- | --- | --- |
| place statement, `workspace.md`'s body | the server's instructions and the `workspace:///place` resource | - |
| checks | a tool that returns when the run ends | a task (the MCP tasks extension), so it runs in the background |
| services | in the place statement; logs, restart and reset as tools | a service ending by itself as an event |
| language server queries | tools | - |
| diagnostics | attached to the result of the server's own write, edit and command tools: what is new and resolved for the files the call changed, after a bounded wait for their versions; and a tool to ask | events (the MCP events extension), with nothing attached to results, delivered by the harness when it chooses, as dax does |
| protected set | refused writes in the server's own tools; the definitive run is the check tool | - |
| consent for a project's commands in a local directory | given beforehand, in the server's flags or config; else those commands are not offered | asked through elicitation |
| peer places | tools to derive a place, name the place a call acts in, bring a derived place's branch back, and end it | a connection of its own for each derived place |

- **The plainer form is chosen by the server, from what the client
  declared,** never by the model, and the place statement says which
  form is in force (that diagnostics come attached, that a check will
  hold the call).
- **Diagnostics attached to a result are still the tool's own result:**
  the server that ran the write is the one that waited. It is the form
  for a harness with no events, and costs context on every changing
  call, which is why a harness with events does not use it.
- **What stays the harness's,** because only it can do it: when events
  are given to the model, how they are presented, what is recorded in
  the session, which place a sub-agent is given, and loading
  instruction files down to a working directory. For peer places this
  matters: a server can keep derived places apart, but a harness that
  gives every sub-agent the same connection and lets each name any
  place has not isolated them, and the server cannot tell. So over one
  connection a peer's place is a separate tree with a separate branch,
  which is what parallel work needs, and "the parent does not read it"
  is the harness's manners; it is isolation only where each place has a
  connection of its own. The place statement says which.
- **A test for each stage:** the part is driven through workspace-mcp by
  a plain MCP client with no extension, and by the command line, before
  dax uses it.

## What was measured

**Diagnostics and versions** (gopls v0.24.0, a three-file module, one
run of each case; rust-analyzer not measured, as no image here has it):

| Case | Open file | Files not open |
| --- | --- | --- |
| a change with an error | published with the version sent, in about 12 ms | - |
| a change that breaks two other files | version sent, 13 ms | no version; one at 13 ms, one at about 1 s |
| ten changes in a row | one publish, for the last version | no version, up to about 1 s |
| a change that moves no diagnostic | still published, with the version | - |
| a file changed on disk and announced | - | no version, about 1 s |

gopls offers no pull diagnostics and reported progress only at start,
so neither is a signal that it has finished. Not shown: whether a
server republishes an unchanged, non-empty list, and any other server.

**What a derived run costs** (docker, 4 CPUs, no network; agenttool's
root module with one edited and one new file; the command compiles and
links every test binary and runs none; one or two runs of each):

| Step | Seconds |
| --- | --- |
| snapshot of the dirty tree (an index of its own, commit, ref) | 0.04 |
| bundle, check and checkout, whole history | 1.4 (1 MB) |
| the same against the source's objects (alternates) | 0.09 (530 bytes) |
| container start: runc / gVisor / Kata | 0.5 / 0.5 to 0.8 / 8.5 to 9.5 |
| build, cold cache | 20 |
| build, source's cache mounted read-only | fails: Go must write its cache |
| build, a copy of the source's cache | 0.3 to copy 130 MB, then 3.5 |
| build, an overlay over the source's cache | 3.3 (18 MB written) |
| build again in the same place (the floor) | 1.0 |

So a derived run is about 3.5 seconds where a cold one is about 20 and
one in place is about 1: Go's cache is keyed by content, and a checkout
at another path with other file times still hits it (10 packages
compiled, against 228 cold). Snapshot and transfer are noise. What this
settles:

- A build cache must be writable and must not be shared: an overlay,
  or a copy where an overlay cannot be made. Which cache lies under it
  is not a question of speed: the source place's own, as measured
  above, is one the place can poison, so the design puts the maker's
  baseline there.
- On Kata the start alone is about 9 seconds, so there a definitive run
  costs that much however warm the cache is. To be said in the place
  statement's terms, not hidden.

**The same on the design as reviewed** (host quarantine with alternates
on the person's objects alone, a baseline cache built at the pin, a
fresh overlay for each run, build and run as two steps; the working
place holds one committed change, one uncommitted and one new test
file):

| Step | Seconds |
| --- | --- |
| snapshot | 0.03 |
| bundle against the pin, unbundle into the quarantine | 0.06 (950 bytes) |
| object check of the new objects alone, at the fetch | 0.06 |
| object check of everything reachable: connectivity / full | 0.16 / 0.47 here; 0.95 / 4.1 on a repository of 6.7k objects |
| clone from the quarantine | 0.06 |
| baseline: build every test binary at the pin, cold | 20.4 (130 MB), once for a pin |
| build step over a fresh overlay of the baseline | 3.0 (10 packages compiled, 18 MB written) |
| run step, each binary with an empty cache | 1.0 |
| one run, end to end | about 4.8 |
| the pair (without, then with, the agent's test file) | about 9.2 |

- A run costs about 5 seconds and a check, being two runs, about 9,
  after a baseline of about 20 once for each pin. In place it is about
  2.
- The object check must be of the new objects, made as they are
  fetched: a walk of everything reachable grows with the person's
  repository.
- One command builds every package's test binary and, when a package
  does not compile, still writes the others and exits non-zero, so a
  baseline at a pin whose tests do not all compile is what builds.
  Binaries are named by a package's last element, so two packages of
  one name need a directory each.

Not shown: any ecosystem but Go, a large repository's build, tests
that call the compiler themselves, or a run with services.

## Stages

Each stage is a release of its own; later ones name what they wait on.
A stage is done when workspace-mcp serves it to a plain MCP client, not
when dax has it. Language servers and the derive line are independent
and may run side by side.

1. `agentecosystem` created, holding the language server client, the
   diagnostics event and the reading of `workspace.md` (its closed
   list, and consent by content). New code only; nothing moves yet.
   workspace-mcp serves the query tools and, for a client with no
   events, diagnostics attached to its own tools' results, so it comes
   to depend on `agentecosystem` here. Local directories first, with
   the event delivered when the model would stop; a publish after the
   final answer is missed until the next input, which is accepted.
2. `Derive` in the maker contract and `checkout`: snapshot, host
   quarantine, running a plan in two steps, the baseline cache (built
   by a plan the caller gives, so no language is needed here), the cap,
   and the operation that brings a branch into a running place. Its
   first work is the measurement taken again on this design.
3. The implementations move to `agentecosystem`; ecosystems become
   pairs; protected sets, the pin, reading the protected tests, the
   plans each ecosystem gives, readers, the table of bends and the
   `test` operation; workspace-mcp and dax change their imports
   in the same step (needs 2). Checks have no services yet.
4. The workspace view and peer places in workspace-mcp and dax
   (needs 2).
5. Services from compose, with the real docker tests on gVisor and
   Kata, and the services option of a check (needs 3 for the option).

## What this does not do

- It does not give the box docker, or any service a route out.
- It does not make a shared place isolating.
- It does not define the presentation that collapses diagnostics events;
  that is agentturn's presenter.
