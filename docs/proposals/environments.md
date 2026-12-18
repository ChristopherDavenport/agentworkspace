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
| origin | a location, or `From` to resume a branch | also another place at a commit (`Derive`) |

Proposed additions to `MakeRequest` (every field still serialises, since
the request crosses MCP):

```go
Services  *ServiceSpec  // a compose file, read and checked by the maker
Protected []Protect     // what the place refuses to write
Derive    *DeriveFrom   // place id + commit per repository, in place of Location
```

`Workdir` is already there and is what a peer's working directory uses.

`Derive` makes a place whose repositories are clones of another place's
at named commits, by the same alternates-and-fetch path `Make` uses for
a location, and whose caches are the source's, read-only. It is what the
definitive test run (part 2) and a peer's clone (part 4) are built on,
so it is built first.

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
| tests | changes source, adds test files, cannot change the original tests or the harness files | implement against given tests |
| source | changes and adds tests, cannot change source | write tests for given code |
| none | changes anything | today |

- **What is in a set** is per ecosystem and lives in `agentlanguages`:
  globs for test files, for the harness files that decide how tests run
  (`go.mod`, `conftest.py`, a jest config, a `Makefile`), and for
  source. A set is those globs resolved against a pinned commit, plus
  any paths the person adds.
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
- **Diagnostics are an event at the end of a round, not a wait in a
  call.** A round is one response's tool calls and their outputs. When
  a round held a call that may have changed files (a write, an edit, a
  command), the client tells the servers which files changed, and one
  `agenttool:event` item is appended after the round's outputs, under
  the server's trigger, before the next request: what is new and what
  was resolved since the last event, for the files the round touched
  and the files those changes broke. A round that changed nothing, or
  whose changes moved no diagnostic, appends nothing. So ten edits in
  one response cost one event, and the states the server published
  between them are never items.
- **Settled is a version, not a time.** The client sends each changed
  file with a version, and a server's diagnostics name the version they
  are for; the event is made from diagnostics for the versions the
  round ended on. A server that has not answered for them when the
  round ends does not hold the request: the event says which files are
  still being checked, and their diagnostics are in the event of the
  round in which they arrive. A bound exists only so a hung server
  cannot hold a round's end.
- **No event wakes the model.** Diagnostics that arrive when no round
  is running (a background build, a peer's work merged, a slow server
  after the last response) wait for the next request and go with it.
  The record keeps each event; what is sent is the latest per file,
  which is a presentation's job.
- **A command's changes** are found by the place, not declared: after a
  command, the files that differ are the ones the servers are told of.
- **Rename and other edits a server proposes.** A server asked to rename
  a symbol changes nothing itself: it answers with the list of text
  edits, across files, that the rename is. The `rename` tool applies
  that list through the place's own writes and returns the files
  changed and a count for each, so one call renames the symbol
  everywhere. It is all or nothing: if any edit falls on a protected
  path or a write is refused, nothing is written and the result says
  which. The same holds for any later tool over a server's edits
  (formatting, a quick fix).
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
| no workdir | today | an environment derived from the parent's at a commit |
| workdir | the same place, rooted lower | a derived environment that may carry only that directory |

- **Shared with a workdir is focus, not isolation.** The peer's file
  tools are rooted at the directory and its commands start there, and
  instruction files load down to it (a peer started in one repository of
  a folder of several loads that repository's rules). A shell in a
  shared place still reaches above it, and the peer's place statement
  says so.
- **Clone is isolation.** The peer's work comes back as `Return` brings
  any place's work back: packed, checked on the host, onto a branch the
  host names. The parent merges it with a tool; nothing else crosses.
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
- **The contract grows** by optional interfaces, as `Starter` is to
  `Workspace`: one for tests (globs, command, reader) and one for a
  language server (command, settle rule), so an ecosystem with neither
  is still an ecosystem.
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
- **Checks generalise tests.** The tests part of the contract is one
  case of a named check: a command, where it runs, the globs it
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

## Stages

Each stage is a release of its own; later ones name what they wait on.

1. `agentlanguages` created; implementations moved; workspace-mcp and
   dax changed to import it. No behaviour change.
2. `Derive` in the maker contract and `checkout`.
3. Protected sets, the tests part of the contract and the `test`
   operation (needs 1 and 2).
4. The workspace view and peer places in workspace-mcp and dax
   (needs 2).
5. Services from compose.
6. Language servers (needs 1; independent of 2 to 5).

## What this does not do

- It does not give the box docker, or any service a route out.
- It does not make a shared place isolating.
- It does not define the presentation that collapses diagnostics events;
  that is agentturn's presenter.
