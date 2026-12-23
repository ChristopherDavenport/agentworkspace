# Behaviours as state machines over the tools

Status: proposal. It stands on `environments.md` and `../derive.md`, and
decides what is served for stage 2 and what stage 1 builds. Where it
and `environments.md` differ on language servers and diagnostics, this
document is the later decision.

## The rule

A harness maps items to items, and only tools create execution. So a
behaviour we want a workspace to control is written here as one state
machine, and it is accepted only when:

1. **Every transition is a tool call,** or the end of something a tool
   call started, which the next result reports. Nothing moves because
   the harness decided so in private.
2. **Every state can be read from a tool result,** by the model and by
   whoever judges the run. A state only the server knows is a defect.
3. **Every served tool is a transition or a read of some machine
   below.** A tool that is only plumbing is not served to the model.
4. **What fixes a machine's rules is not a transition the model has.**
   The model moves through the machine; it does not redraw it.

The tools are the alphabet. The behaviours are the machines. A tool set
is right when the machines can be written with it and with nothing
else.

Each row names who makes the transition: **model** (a tool the model
calls), **harness** (a tool the client program calls, never offered to
the model), **place** (something a call started has ended, or the place
has; the next result that touches it says so).

There are no event items in this document. Language server diagnostics
were to arrive as events; they are tools only for now (machine 3), and
the event is the recorded return point.

## Machine 0: the place

Already built; written down because the others hang from it.

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| not made | `make` | harness | running | the place statement |
| not made | `make` with a redeem secret (machine 2) | harness | running, derived | the statement, saying it is derived and whose `return` it feeds |
| running | `return` | harness | returned | what landed, per repository; and for each check, whether the returned tree was passed (machine 1) |
| running | `abandon` | harness | ended | what was discarded |
| running | the session ends | place | returned, or left for `sweep` | read by `status` in a later session |
| running, derived | the session ends | place | resting (machine 2) | read by the parent's `derived` |
| running, derived | the parent drops it | place | ended | the child's next call of any tool is refused, saying the parent dropped it |
| running, derived | the parent's place ends | place | running, derived | nothing: the child goes on |
| returned, ended, left | `sweep` | harness | ended | what it finished or removed |
| any | `status`, `discards` | either | same | the state, read |

The rules (mode, network, limits, image, the pin, the ignore rules as
they stood, the checks) are fixed at `make` and no tool changes them.

## Machine 1: verified work

The behaviour: *the tests are not the model's to change, and a pass
means the model's source passed the person's tests.* Its inverse is the
same machine with the other set protected: *the source is not the
model's to change, and a pass means the model's tests pass over the
person's source.*

**What fixes the rules.** A check is a name, a plan (build and run
commands, the patterns restored from the pin, the patterns removed) and
whether writes to its restored patterns are refused. Checks are named
by configuration the model cannot write: the server's own config now,
which is never read from the place's working tree, and `workspace.md`
at the pin from stage 3. The model names a check; it never gives a
plan. Serving `Run` with a plan from the caller would let the model
choose what is restored, which breaks rule 4, so the raw operation is
not a model tool.

**The state** is a pair, for each check: the last run, and whether the
tree is still the tree that run was of. Nothing watches writes; the
second member is computed when read.

- **A tree's name `s`** is the tree oid of each repository (gitlinks
  included) over tracked files and untracked files that the ignore
  rules recorded at `make` do not exclude. It is a tree, never a
  commit: committing without changing a file does not change `s`. A
  file the place's own ignore rules hide is still in `s` when the
  recorded rules do not hide it.

| Last run | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| none, or any ended run | `check` name | model | running(s) | `s`, and the run's number |
| running(s) | every command exits 0 | place | passed(s) | definitive; what was restored and removed; what differs from the pin outside the restored set; each command's status and clipped output |
| running(s) | a command fails, times out, overflows or does not run | place | failed(s) | the same, and which command and why |
| running(s) | the run could not be made: the cap, no pin, a baseline that could not be built | place | refused | which, and what would clear it (`sweep`, a place made from the person's tree); no run number |
| running(s) | the task is cancelled | model or harness | cancelled(s) | cancelled; nothing of the run is kept |
| running(s) | the place ends | place | cancelled(s) | read by nobody: the place is gone |
| any | `check_status` | either | same | for each check: the last run's state, number and `s`, or that one is running; and whether the tree now is `s` |

- **Done is a state, not a claim:** last run `passed(s)` and the tree
  now is `s`. A harness or a grader reads it with the tool the model
  has, and `return` reports it for the tree it returns.
- **What done covers** is said in every result: tracked files and
  untracked files not ignored at `make`. A file outside that was in
  neither the run nor `s`.
- **A protected write is refused, and that is a result too.** `write`
  and `edit` to a path a check restores say so and name the check. A
  command may still change such a file; the run restores it, and the
  result's `restored` list names every path it laid over, so the model
  learns its edit did not count.
- **Not definitive is said.** Where there is no maker (a local
  directory), `check` runs the same commands in place and the result
  says `definitive: false`. The machine is the same; the claim is
  weaker and stated.
- **Long runs.** With tasks, `check` is a task and the row out of
  running(s) is the task's result. Without, the call returns when the
  run ends. There is no third form.
- **Output.** A result carries each command's output clipped to a
  bound. `check_output` (run, command, offset) reads the rest. A run
  older than the maker keeps is answered as expired; every `check`
  result says how many runs are kept. Host paths are never in a
  result: the model cannot open them.
- **`check_status` costs a hash** of every changed and untracked file,
  in the place. It is bounded in time; past the bound it answers
  "unknown, the tree is too large to compare" and never "still `s`".
- **Two `check` calls at once** on one place run in turn; each result
  names its own `s`.
- **A refused run has no number,** with tasks or without: the refusal
  is the task's result or the call's.
- **`s` is git's view,** after the place's clean filters and
  attributes, as what `return` carries is. The recorded ignore rules
  are the exclude file the maker wrote at `make`; a tracked
  `.gitignore` is the tree's own and an edit to it changes `s`.
  `check`, `check_status` and the tree `return` reports are named by
  one script, so they cannot disagree.

## Machine 2: a peer's place

The behaviour: *a peer works in a copy of the place as it stood; its
work reaches the parent only when the parent brings it, and the parent
cannot read the copy.*

`derive` gives two names, with different secrecy:

- **The redeem secret** goes to the harness alone. It opens the derived
  place from a new session, once at a time: it is also how a continued
  peer finds its place again after its session ended. It is never in a
  result the model sees, a ref name or a statement.
- **The handle** is short and public, and means something only inside
  the parent's session. `bring`, `derived`, `drop` and the ref names
  use it. Knowing it opens nothing.

The parent's view, by handle `h`:

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| none | `derive` | harness (parent session) | offered(h) | `h`, the redeem secret, the tree `s` it was taken from |
| none | `derive` from a derived place | harness | offered(h) | as from any place |
| offered | a connection opened with the secret, or `make` with it in a new session | harness | working | to the child: its statement |
| offered | not opened within the bound (minutes) | place | gone | `derived` says expired |
| working | the child's session ends, unreturned | place | resting | - |
| resting | a connection opened with the secret, or `make` with it in a new session | harness | working | to the child: its statement, as it left the place |
| working | the child's `check` (a plan run over its place) | harness (child) | working | machine 1's result for the child's tree; `Restore` lays back the person's tests from the root parent's pin, the run place is throwaway, is listed under no one and derives nothing |
| working | the child's `return` | harness (child) | held | to the child: the heads held, per repository |
| working | the child's `abandon` | harness (child) | gone | - |
| held | `bring` h | model or harness (parent) | brought | the refs written, `refs/remotes/derived/<h>/…`, with the host's oids |
| brought | `bring` h | same | brought | the same refs; nothing new |
| offered, working, resting | `bring` h | same | same | refused, naming the state: nothing is held yet |
| any but gone | `drop` h | harness (parent) | gone | what was ended or dropped: a working child is stopped, held heads are named |
| held | the holding passes a bound, at a `sweep` | place | gone | the work is landed as a branch in the person's repository; `derived` says landed |
| brought | a bound passes since the `bring`, at a `sweep` | place | gone | `derived` says brought |
| any | `derived` | either (parent) | same | each handle: its state, and for held and brought the heads |

- **No call reads the child.** The parent has a handle and no place id,
  and no tool takes a handle and returns a file. Isolation is not a
  check made on each call; there is no call to check.
- **The child's view is machine 0.** Its statement says its `return`
  gives its work to the parent, not to the person, and its tools are
  its own: the parent's place matters at the `derive` and not after.
- **Offered, working and resting each hold a place against the cap.**
  Expiry, `drop`, `return` and `abandon` free it. `derived` shows what
  is held.
- **Merging is not in the machine.** After `bring` the refs are in the
  parent's repository and merging is the model's own git, which
  machine 1 then sees as a different tree.
- **`derive` is the harness's,** called when it creates a peer with
  `place: clone`. `bring` is the model's: it moves no trust, and the
  model is the one that merges.
- **The child is never wider.** The limits and network are the
  parent's or narrower; `derive` refuses otherwise.
- **One server process holds the parent and its children.** A maker's
  place has one holder, a process. So a secret is redeemed at the
  server that made it, each session owns its place inside that server,
  and `drop` reaches a working child because the same process holds
  both. A child in another process is not offered.
- **The secret is kept as a hash,** mapped to the place, and opens it
  only from offered or resting. It is forgotten at `drop`, expiry, the
  child's `return` or `abandon`, so a leaked secret opens nothing
  that was returned.
- **Resting is bounded.** A resting child's container is stopped after
  a bound and started again when opened; `sweep` abandons a resting
  child past the bound, whatever became of the parent.
- **The server makes places generally: many connections, a place
  each.** One server process may be reached by any number of
  connections at once, each a session with a place of its own: made
  from the location, or opened with a redeem secret. Over standard
  input and output that is one connection, which is the case built
  first; asked to listen, the same server takes more over HTTP on this
  machine, each presenting the server's token. A peer's place is then
  nothing special: its agent's connection opens it. The parent cannot
  read it because no call of the parent's session names it, as before.
- **A secret given with the connection, not in a call.** A connection
  may present a redeem secret as it is opened (a header). Its session
  is then the child's from its first request, and `make` is refused in
  it. A harness that only passes tools to models can so give a
  sub-agent its place without the secret ever being an argument a
  model writes or a transcript holds. `make` with a secret stays for a
  harness that calls the lifecycle itself.
- **The floor: a `place` argument, which is focus and not isolation.**
  Some harnesses give a sub-agent no connection of its own. For those,
  and only when the server's configuration turns it on, the place's
  file and command tools take an optional `place`: a peer's public
  handle. A call naming it acts in that peer's place. The parent's
  model can name it too, so nothing is kept from the parent; the
  statement says so, and a child's processes and resources are not
  reached this way.
- **Not built: a mark in a call's metadata.** One connection could
  carry every place with isolation if the harness marked each call out
  of the model's sight. It was designed and set aside: it needs the
  mark carried through the tool contract, the claims, tasks, processes
  and resources, and the hosts that could write it can open a second
  connection as easily.
- **A harness may let the model end a peer.** `drop` stays the
  harness's, since it destroys work no call can read first. A harness
  that offers the model a way to end a peer (dax's `peer_close`) puts
  the call under its policy: ending a peer whose place is held or
  brought, or was never opened, is plain; ending one that is working
  or resting, whose work the parent has not been given, asks first, and
  the result says what was dropped.

## Machine 3: a language server

The behaviour: *project code runs to analyse the project only when
starting it was allowed, and what a server knows reaches the model only
when the model asks.* One machine for each (ecosystem, directory) pair.

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| off | a query, or `language_server` start, and the start is allowed | model | starting | a query waits for ready within a bound; start returns the state |
| off | the same, and the start is not allowed | model | off | no server; the command that would start it; what would allow it |
| starting | the server answers `initialize` | place | ready | the query's answer |
| starting | the bound passes or the process ends | place | failed | what the server printed, clipped |
| ready | the process ends | place | failed | the next query says the server ended, with what it printed |
| failed | a query | model | failed | failed, and that `language_server` start tries again |
| failed | `language_server` start | model | starting | - |
| starting, ready, failed | `language_server` stop | model | off | queries waiting on it answer "stopped" |
| starting | a second query | model | starting | it waits on the same bound as the first |
| any | `language_server` status | either | same | each pair: its state, its command, how many times it has been started |
| any | the place ends | place | off | - |

- **A write starts nothing.** Only a query or an explicit start does,
  so every start is a call whose result reports it.
- **Allowed** is decided where the call is decided. In a harness with a
  policy, a start is a command under it, as `bash` with that argument
  list would be. Served by workspace-mcp, there is no one to ask: the
  server's config says beforehand which pairs may start a server, and
  the refusal names the setting.
- **No restart behind the model's back.** A server that dies is failed
  until a call starts it; the count of starts is in `status`. One
  agent's stop or start ends another's queries in flight, which answer
  "the server was restarted".
- **The queries are reads:** `definition`, `references`, `hover`,
  `symbols`, `rename` and `diagnostics`. `rename` returns the edits and
  applies none.
- **Files reach the server when a query needs them.** Before a query is
  answered, the client tells the server of the files that changed since
  it last looked (the place's own listing of changed files, by content
  hash), so the answer is about the tree as it is. This is part of the
  read: it changes the server's view and no state of this machine. It
  is bounded as `check_status` is, and past the bound the answer says
  the server may be behind.
- **`diagnostics` says how sure it is.** For a file or the place it
  returns the current lists, bounded, errors first. It waits, within a
  bound, for the server's answer for the versions it just sent; a file
  the server has not answered for is listed as unsettled with what is
  known. A list is never given as final when it is not.
- **Nothing is pushed.** No event, and nothing attached to the result
  of a write or a command. The model learns what it broke by asking.
- **The return point.** If runs show the model not asking, or building
  on broken code for many rounds, the next step is delivery by event
  when the model would stop. That needs one addition to agentturn
  first: a watched source that builds its payload when the agent takes
  it. Today a source can only hand an event over with its content
  fixed (`watchSink.Emit`), so one waiting event goes stale while the
  model works; the single merged event `environments.md` describes
  cannot be built without that addition. What to measure: how often a
  run ends with diagnostics the model never read, and rounds between a
  diagnostic appearing and the model's first `diagnostics` call.

## Machine 4: a service

The behaviour: *a place may have working dependencies beside it (a
database, a queue) that it reaches by name, that reach nothing but each
other and the place, and that live and die with it.* One machine for
each service of a place. The services come from a compose file the
harness reads at `make`; the model cannot name a service, an image or a
command that is not in it (rule 4).

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| none | `make`, and every service becomes ready within the bound | harness | ready | the place statement lists each service: name, address, state |
| none | `make`, and a service fails to start or to become ready | harness | none | `make` fails: the service, its state, what it printed, clipped; nothing is left behind |
| ready | its health check fails | place | unhealthy | the next `services` says so |
| ready, unhealthy | its process ends | place | ended | the next `services` says so, with the exit status |
| unhealthy | its health check passes | place | ready | - |
| any | `services` | model | same | each service: state, address, exposed ports, how many times it was started, since when |
| any | `service_logs` | model | same | what it printed, clipped, with a cursor for more |
| ready, unhealthy, ended, failed | `service_restart` | model | starting | the service starts empty (its container and the volumes only it mounts are made anew); it waits for ready within the bound and returns the state reached |
| starting | ready within the bound | place | ready | the waiting call's result |
| starting | the bound passes or the process ends | place | failed | what it printed, clipped |
| starting | `service_restart` | model | starting | refused: already starting |
| any | the place ends (`return`, `abandon`, `sweep`, `drop`) | harness | none | - |

- **The compose file is plain data by the time the maker sees it.** A
  reader (a nested module, since YAML is a dependency) turns the file
  into `[]Service`, a struct that can only say what is honoured: image,
  command, entrypoint, environment with values, user, working
  directory, health check, `depends_on`, `tmpfs`, named volumes, limits,
  exposed ports. A key that is not honoured or overridden is refused by
  the reader, every refusal joined, naming service and key. The maker
  checks the data again (names, limits against its caps, a cycle in
  `depends_on`), so a caller that builds `[]Service` by hand gets the
  same bounds.
- **Images are chosen from a list, and not pulled.** The program's
  configuration lists the images a service may use; the compose file
  picks from it, and an image not listed fails `make` naming it and the
  setting. Otherwise naming any image on the host, with a command of
  the file's choosing, would read that image out to the place. A listed
  image must be on the host, as the place's image must: pulling is the
  harness's, before `make`. The image is recorded by its content id,
  and every later start (a restart, a peer's instances, a run's) uses
  that id, never the tag.
- **The file is the person's, not the agent's.** A compose file inside
  the location is read at the pin, never from a place's working tree,
  so nothing the model wrote decides a service. A file outside the
  location is read as it is.
- **Two networks.** The services and the place share an internal
  network of the environment's own, made as the `allow` network's is:
  internal, gateway isolated, IPv6 off by name, not the default
  bridge. An `allow` place's egress proxy stays on a network of the
  place's alone, so no service reaches it, and the place's proxy
  variables exempt the service names. Services never have a route out.
  A `none` place with services is on that internal network (docker
  cannot add a network to a container that has none), and its
  statement says "internal network, no route out", not "none".
- **A service is held as a place is,** with what an image needs to
  start as a service: the place's runtime, the maker's labels and
  names, limits under the maker's caps and a cap on all services
  together, no new privileges, no host mounts, no published ports, and
  four capabilities (`CHOWN`, `FOWNER`, `SETGID`, `SETUID`: what an
  entrypoint needs to hand a data directory to its own user and become
  it). Under runc a service's root is the host's uid 0 with those four
  and nothing mounted from the host; under runsc and Kata it is not.
- **Nothing a service writes is unbounded.** The root is read-only. A
  memory-backed, size-capped mount is put at every path the image
  declares as a volume, at `/run` and `/tmp`, at each `tmpfs` of the
  file (the size is the maker's), and at each named volume; all are
  labelled and removed with the environment. They count against the
  service's memory limit, and a service killed for memory is shown as
  `ended (out of memory)`. Its output is kept to a bounded size. If a
  stock image cannot start so, a real test decides what is relaxed,
  and this line is changed to say it.
- **Health checks are bounded.** A check runs in the service's own
  container as the service, by the docker daemon, so its interval,
  timeout, start period and retries have floors and caps. A service
  with no health check is ready when it is running. An unhealthy
  service's last check output is in `services`, clipped and cleaned.
- **A restart touches one service and starts it empty.** Every directory a
  service writes is in memory, so nothing it wrote survives: a volume shared with
  another running service keeps its contents, and dependents are not restarted
  (the result says so).
- **Nothing restarts behind the model's back.** The restart policy is
  the maker's: none. A service that ends is ended until a call starts
  it, and the count of starts is in `services`.
- **Nothing is pushed.** A service that ends is learned by asking, or
  by the failure of what used it. An event under the place's producer
  is the return point, as for machine 3.
- **A check may name services** (`services: [db]`, default none). A
  definitive run then gets instances of its own, fresh, on a network of
  the run's own, removed with the run; the result lists them and says
  if one ended during the run. The place's own services are never the
  run's. An in-place check uses whatever the place has and says so.
- **A peer's place has its own instances** of its parent's services,
  fresh: a shared database would be a channel between two places that
  may not read each other. They count against the maker's cap on
  services, and a `derive` past it is refused with the reason.
- **Elsewhere.** A local directory and a remote workspace start
  nothing: the person's own services, if any, are theirs. The tools
  are not served there, and the place statement has no `services`.

## Where a machine's rules come from: `workspace.md`

Rule 4 says what fixes a machine's rules is not a model transition. So
far the rules came from two places: what an ecosystem ships (a Go
module has `go-test`) and what the person configured for the harness.
A project has rules of its own (its lint, its generator's verify step,
the database its tests need), and without a place to say them every
harness needs outside knowledge of every project. `workspace.md` is
that place: to a workspace what a compose file is to its services. It
adds no machine and no tool. It is a third source for machines 1, 3
and 4.

```markdown
---
checks:
  lint:
    description: static analysis
    run: ["golangci-lint", "run", "./..."]
    timeout: 5m
  integration:
    build: ["go", "test", "-c", "-o", "{out}/it.test", "./integration"]
    run: ["{out}/it.test"]
    reader: exit
    restore: ["**/*_test.go", "**/testdata/**"]
    services: [db]
    env: {DATABASE_URL: "postgres://postgres:example@db:5432/app"}
services:
  file: compose.yaml
---
Run `lint` before `integration`; the integration tests need the `db`
service and take a minute.
```

- **Who wins, by name.** The person's configuration replaces anything
  of the same name. A project adds checks and may not take a name an
  ecosystem ships: a project's `go-test` is refused with a note that
  says to name it differently, since a weaker check under a shipped
  name would be read as the shipped one, with its protections. Only
  the person replaces a shipped check. `check_status` says where each
  check came from.
- **A closed list, as the compose reader's.** The front matter may
  say: `checks` (for each: `description`, `build` and `run` as argument
  lists or lists of them, `dir`, `env`, `timeout`, `reader` by name,
  `restore` and `remove` patterns, `services`), `services.file` (the
  compose file's path), and `language_servers` (a command for an
  ecosystem; read and checked now, in force in a second step). Every
  other key is refused, naming file, key and line, never quoting a
  value. Nothing in the list runs on the host or reaches outside: no
  image, no cache, no fetch, no host, no secret, no limit. A project
  may change how its checks run and may not change what the maker
  does. An `env` name the docker client or the C library reads is
  refused, and a `timeout` over the maker's cap refuses that check
  alone. The reader is a nested module (YAML is a dependency); what it
  returns is plain data.
- **Which file is read: the person's, as they left it.** In a place
  cloned from the person's directory, that is the file in their
  directory when the place is made, uncommitted edits included: it is
  what the place's pin holds, the agent cannot write it, and a
  definitive run restores every `workspace.md` from the pin. The
  compose file `services.file` names is read the same way.
- **Where an earlier session could have written the file, it is not
  in force.** A place over the person's own directory (rw mode) ends
  by moving the person's HEAD to the session's commits, so there a
  `workspace.md` in the directory may be an agent's. So may the file
  of a place resumed from a branch an agent wrote. In both, the checks
  and services of the file are not in force and the statement says
  why; consent by content, as in a local directory, is the later step
  that brings them back.
- **A check that restores nothing is not definitive.** A project may
  write a check with no `restore`: it runs in a fresh place and
  protects nothing, so its result says `definitive: false` and why.
- **Several files.** A `workspace.md` lower in the tree adds checks
  for its own directory and overrides nothing above: its checks run
  there (`dir` is relative to the file and cannot leave its
  directory), and their names carry the directory's slug (`lint-web`)
  by the rule an ecosystem's checks below the root use, with a suffix
  when two would collide. Only the root file may name
  `services.file`. The files are found by the walk that finds
  ecosystems, with its skips and bounds on count, depth and size;
  past a bound the statement says which were not read.
- **Services stay bounded by the person.** `services.file` chooses the
  compose file; the images a service may use are still the person's
  list, and with no list a project's services are refused with the
  setting's name. The person's own `file` wins.
- **The body is context,** shown in the place statement under a line
  that says it is the project's text and not the person's or the
  harness's, cleaned, clipped to a few kilobytes, each line prefixed
  so it cannot pass for a line of the statement. It is read as an
  instruction file is, needs no consent, and decides nothing.
- **Outside a made place a project's commands need consent.** In a
  box, a command from `workspace.md` runs inside the isolation the
  person chose. In a local directory the same line is a command on
  the person's machine from a file that arrived with a clone. There a
  project's check carries a claim that names its file's content hash,
  so the first run asks, showing the file, the command, its directory
  and its environment; a grant covers that content alone, and a
  changed file asks again, whoever changed it. Consent covers the
  line, not the scripts it calls, as running a project's tests does.
  Served by workspace-mcp with no one to ask, a setting gives the
  consent beforehand and is off by default. Services are not started
  there.
- **What the first step does not do,** and says: no baseline for a
  project's check, so its build is cold in each run; ignored
  directories are not carried, so a check that needs `node_modules`
  or a virtual environment fails in a definitive run (dependencies
  that live in the maker's caches, Go's and cargo's, work); a command
  the image lacks is reported as that; language server commands are
  not in force; a project check passes on its exit status and its
  reader's failures, with no list of expected tests.

## What the test of the rule found

Applying the four rules to what stage 2 built and stage 1 planned:

1. **`Run` with a caller's plan is not a model tool** (rule 4). It is
   served as `check` by name, with plans from configuration.
2. **`RunResult.Dir` and `CommandResult.Output` are host paths** the
   model cannot read (rule 2). The served result carries clipped
   output and `check_output` reads the rest.
3. **Kept runs expire silently** (rule 2). The result says how many are
   kept; an expired read says expired.
4. **"Is the tree still what passed" had no read** (rule 2). Added as
   `check_status`, by tree comparison under the ignore rules of `make`.
5. **`Derive` and `Bring` named places by id,** which a box session
   never shows. Served through a redeem secret and a handle.
6. **A peer continued after its session ended had no way back** to its
   place. The redeem secret opens it again.
7. **The box serves one lifecycle set while `maker.Set` is served by
   nothing** (rule 3). `maker.Set` is removed, or kept for a
   harness-side client; decided when built.
8. **A write that started a language server** was a transition no
   result reported (rule 1). Removed.
9. **The merged diagnostics event could not be built** on agentturn as
   it is, and its states were the client's alone (rule 2). Deferred
   whole; diagnostics are a read.

## What is served, and to whom

| Tool | Machine | Model | Harness only |
| --- | --- | --- | --- |
| `make`, `return`, `abandon`, `sweep`, `discards` | 0 | | yes |
| `status` | 0 | yes | |
| `check`, `check_status`, `check_output` | 1 | yes | |
| `derive`, `drop` | 2 | | yes |
| `bring`, `derived` | 2 | yes | |
| `language_server` (status, start, stop) | 3 | yes | |
| `definition`, `references`, `hover`, `symbols`, `rename`, `diagnostics` | 3 | yes | |
| `services`, `service_logs`, `service_restart` | 4 | yes | |

"Harness only" is a set the client does not put in the model's tool
list, as `make` and `return` are today.

## Order of building

1. workspace-mcp, on agentworkspace v0.0.20: `check`, `check_status`,
   `check_output` over `PlanRunner`, with checks named in the box
   config, and the check state in `return`'s result. Then `derive`,
   `make` with a secret, `bring`, `derived`, `drop`.
2. `agentecosystem`: the language server client with machine 3 as its
   state, tested against a scripted server and against gopls; then the
   tools over it, for a local directory first. workspace-mcp serves
   them after.
3. Stage 3 moves where checks are named, to `workspace.md` at the pin,
   and adds result readers. The machines do not change.

What agentworkspace itself needs for 1, found while writing this: a
tree name under ignore rules recorded at `make`; and a derived place
that rests when its session ends and can be opened again. Each is confirmed against
`checkout` before it is built.
