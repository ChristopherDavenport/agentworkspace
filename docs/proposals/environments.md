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
| ecosystems | names | unchanged; the implementations move to `agentlanguages` |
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
- **It crosses as work does.** The snapshot is packed in the source
  place and checked on the host before the derived place fetches it:
  the channel `Return` already uses, so deriving opens no new way out
  of a place.
- **What is not carried:** ignored files (build output, vendored
  dependency trees) and files outside the repositories. Dependencies
  reach the derived place through the source's caches, mounted
  read-only; a build cache is the derived place's own, an overlay over
  the source's (or a copy of it), since a compiler must write its cache
  and must not write the source's.
- **Cost.** A derived place that compiled from cold on every run would
  not be used. Measured for Go ("What was measured", below): about 3.5
  seconds with the cache carried, against 20 cold and 1 in place.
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
- **Honoured:** `image` (by tag or digest), `environment`, `command`,
  `entrypoint`, `healthcheck`, `depends_on`, `user`, `working_dir`,
  named `volumes` (made per environment, removed with it), `tmpfs`,
  resource limits (capped by the maker's `MaxLimits`), `expose`.
- **Overridden:** `networks` and `network_mode` (the environment's
  internal network replaces them; service names resolve on it),
  `restart` (the maker's), `container_name` and `labels` (the maker's,
  so `Sweep` finds them), runtime (the box's).
- **Refused:** `ports`, host bind mounts and any mount of the docker
  socket, `privileged`, `cap_add`, `devices`, `pid`, `ipc`, `userns_mode`,
  `security_opt`, `sysctls`, `extra_hosts`, `build`, `extends`,
  `include`, `env_file`, `secrets` and `configs` from host files,
  `profiles`, and interpolation from the host's environment.
- **The box is not a service.** The maker adds it to the network. A
  compose service may not take its name.
- **Images** are pulled on the host by the maker before the network is
  made, as `fetch` brings dependencies: the pull is the only step with a
  route out, and the services start without one. Which registries may
  be pulled from is the program's allow-list.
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

Open: gVisor and Kata behaviour of the internal network with several
containers (to verify with real docker tests).

## Part 2: protected sets and the definitive run

A protected set is a parameter of the place, not a kind of place:

| Set | The agent | Use |
| --- | --- | --- |
| tests | changes source, adds test files, cannot change the original tests or the test runner's own files | implement against given tests |
| source | changes and adds tests, cannot change source | write tests for given code |
| none | changes anything | today |

- **What is in a set** is per ecosystem and lives in `agentlanguages`:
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
  could have bent the run is in front of whoever reads the result. The
  person may add a manifest to the set where no dependency is expected.
- **In the working place** a write to a protected path is refused with
  an error that names the set, by the place's write tools and, for a
  container, by read-only mounts where the layout allows. This is a
  signal to the model, not the guarantee: a shell can still reach files
  a mount does not cover.
- **The guarantee is the run.** A `test` maker operation derives a
  throwaway place from the working place's current tree, lays the
  protected paths from the pinned commit over it, and runs the
  ecosystem's test command there, with no network. Whatever the working
  place did to a protected path is not in that run. When a set is in
  force this run is the result that counts; with no set, tests run in
  place as now and the operation is not offered.
- **New files** inside a protected glob (a new `_test.go` beside
  protected tests) are allowed when the set says so: the set protects
  the files that existed at the pinned commit, and the overlay restores
  only those.
- **The result** is read by the ecosystem's reader (`go test -json`,
  JUnit XML) into one bounded shape: counts, and each failure with its
  name, location and clipped output. Passing tests are counted, not
  listed.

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
  The client, in `agentlanguages`, speaks to it over the process's pipes.
- **Queries are tools:** definition, references, hover, document and
  workspace symbols, rename, and diagnostics for a file or the place.
  Results are locations and clipped text, bounded.
- **Diagnostics are an event, not a wait in a call.** A language server
  is a watched source (`Agent.Watch`), so what it reports is recorded as
  `agenttool:event` items under the source's trigger, with no tool call
  behind each. An event holds what is new and what was resolved since
  the last one, for the files changed and the files those changes
  broke; a change that moves no diagnostic makes none.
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
  catch up, and the last drain waits only that quiet period, bounded.
- **No event starts a run.** Diagnostics that arrive when no run is
  going (a background build, a peer's work merged) wait for the next
  input and go with it; the source is given no consent to wake the
  model. The record keeps each event; what is sent is the latest per
  file, which is a presentation's job.
- **A command's changes** are found by the place, not declared: after a
  command, the files that differ are the ones the servers are told of.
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
  host names. A tool of the parent's brings that branch into the
  parent's place, and nothing else crosses. Merging it is git in the
  parent's place, as any merge is: a conflict is files with markers for
  the parent to resolve, not a state of the tool.
- **No wider than the parent.** A derived place's network, limits,
  services and protected set are the parent's or narrower, checked by
  the maker, as a child's tools and grants are.
- **Services** are the peer's own by default, from the same compose
  file, so two peers do not share database state.
- **The record.** The peer's session carries its own place statement and
  the id of the place it was derived from.

Root addition for the shared case: a view of a `Workspace` rooted at a
directory inside it, which keeps every rule of RFC 0001 (a name that
leaves the view is `ErrOutside`) and runs `workspacetest.Run`.

- **The parent does not read a clone peer's place.** While the peer
  works, what the parent knows of it is what the peer says: it talks to
  it as a peer. The files reach the parent as the returned branch.

## A repository for languages: `agentlanguages`

The language work is about 4,200 non-test lines here now (`ecosystem`,
`ecosystemtest`, `fetch`). Parts 2 and 3 would roughly double it and
bring a JSON-RPC client, while this root module imports the standard
library alone.

- **Stays here:** `fetch`, which is place machinery and names no
  language, and the `Ecosystem` contract (`ecosystem/ecosystem.go`), as
  what a place needs to know about a language. `checkout` and
  `container` keep importing only these.
- **Moves to `agentlanguages`:** `FromConfig`, `Detect`, `Shipped` and
  `ecosystems.json`, the conformance table, and everything new: test
  globs, commands and result readers, protected-set globs, the language
  server client and each language's server configuration.
- **Why the contract stays:** `checkout` is in the root module and
  imports `ecosystem`, which imports `fetch` and the root. A contract
  that moved out would have the two repositories import each other.
- **The contract does not grow.** Checks and language servers add no
  interface here. `agentlanguages` resolves the ecosystems and the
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
- **Three sources of an ecosystem, later ones over earlier, part by
  part:** the shipped config in `agentlanguages`; the program's own
  (config or a Go implementation it registers); the project's, in a
  file in the repository. A project may redefine one part of a shipped
  ecosystem (its test command, say) and keep the rest, or declare an
  ecosystem no one ships.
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
- **Project text never widens the place.** A project's file is read from
  the pinned commit, not the working tree, so the agent cannot rewrite
  the rules it runs under. What it declares runs inside the place, with
  the place's network and limits. It may not add fetch hosts, registry
  hosts, host-side commands or secrets: those parts are the program's
  and the person's alone, and a project file naming one is refused with
  the reason. A protected set always includes the project's file.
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
or `agentlanguages` and is served by workspace-mcp (`serve` for a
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
  place has not isolated them, and the server cannot tell.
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

- The derived place's build cache is an overlay over the source's, or a
  copy where an overlay cannot be made; never the source's cache
  mounted read-only (it fails) or read-write (the run would change it).
- On Kata the start alone is about 9 seconds, so there a definitive run
  costs that much however warm the cache is. To be said in the place
  statement's terms, not hidden.

Not shown: any ecosystem but Go, a large repository, or a run with
services.

## Stages

Each stage is a release of its own; later ones name what they wait on.
A stage is done when workspace-mcp serves it to a plain MCP client, not
when dax has it.
Language servers and the derive line are independent and may run side
by side.

1. `agentlanguages` created, holding the language server client and the
   diagnostics event. New code only; nothing moves yet. Works in a
   local directory first, with the event delivered when the model would
   stop, which needs nothing from agentturn. Delivery at each round is
   taken up only if that measures badly.
2. `Derive` (snapshot, cap) in the maker contract and `checkout`.
3. The implementations move to `agentlanguages`, with protected sets,
   check plans, readers and the `test` operation, and workspace-mcp and
   dax change their imports in the same step (needs 2). The move waits
   for here because this is the first stage that needs it.
4. The workspace view and peer places in workspace-mcp and dax
   (needs 2).
5. Services from compose, with the real docker tests on gVisor and
   Kata.

## What this does not do

- It does not give the box docker, or any service a route out.
- It does not make a shared place isolating.
- It does not define the presentation that collapses diagnostics events;
  that is agentturn's presenter.
