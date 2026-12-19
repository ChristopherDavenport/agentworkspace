# Behaviours as state machines over the tools

Status: proposal. It stands on `environments.md` and `../derive.md`, and
decides what is served for stage 2 and what stage 1 builds.

## The rule

A harness maps items to items, and only tools create execution. So a
behaviour we want a workspace to control is written here as one state
machine, and it is accepted only when:

1. **Every transition is a tool call or an event item** from a named
   producer. Nothing moves because the harness decided so in private.
2. **Every state can be read from a tool result,** by the model and by
   whoever judges the run. A state only the server knows is a defect.
3. **Every served tool is a transition or a read of some machine
   below.** A tool that is only plumbing is not served to the model.
4. **What fixes a machine's rules is not a transition the model has.**
   The model moves through the machine; it does not redraw it.

The tools are the alphabet. The behaviours are the machines. A tool set
is right when the machines can be written with it and with nothing
else.

Each machine names who may make each transition: **model** (a tool the
model calls), **harness** (a tool the client program calls, never
offered to the model), **producer** (an event item from the named
source), **place** (the end of the place itself, which the next result
reports).

## Machine 0: the place

Already built; written down because the others hang from it.

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| not made | `make` | harness | running | the place statement |
| running | `return` | harness | returned | what landed, per repository |
| running | `abandon` | harness | ended | what was discarded |
| running | the session ends | place | returned, or left for `sweep` | read by `status` in a later session |
| any | `status` | either | same | the state, read |

The rules (mode, network, limits, image, the pin) are fixed at `make`
and no tool changes them after.

## Machine 1: verified work

The behaviour: *the tests are not the model's to change, and a pass
means the model's source passed the person's tests.* Its inverse is the
same machine with the other set protected: *the source is not the
model's to change, and a pass means the model's tests pass over the
person's source.*

**What fixes the rules.** A check is a name, a plan (build and run
commands, the patterns restored from the pin, the patterns removed) and
whether writes to its restored patterns are refused. Checks are named
by configuration the model cannot write: the server's config now, and
`workspace.md` at the pin from stage 3. The model names a check; it
never gives a plan. Serving `Run` with a plan from the caller would let
the model choose what is restored, which breaks rule 4, so the raw
operation is not a model tool.

**The state** is of the place's tree, for each check:

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| unverified | `check` name | model | running(s) | the snapshot `s` it took, as an oid for each repository |
| running(s) | the run ends, every command exit 0 | place | passed(s) | definitive, what was restored and removed, what differs from the pin outside the restored set, each command's status and clipped output |
| running(s) | the run ends otherwise | place | failed(s) | the same, and which command failed, timed out, overflowed or did not run |
| passed(s), failed(s) | a `write`, `edit` or command that changes a tracked or untracked file | model | unverified | nothing by itself; see the read |
| any | `check_status` | either | same | for each check: the last result's snapshot and outcome, and whether the tree is still that snapshot |

- **The snapshot is the state's name.** A result is about `s`, not about
  "the place". `check_status` compares the last `s` with a snapshot of
  the tree now, so "passed" and "passed, then changed" are different
  answers and neither needs the server to watch writes.
- **Done is a state, not a claim:** `passed(s)` with the tree still `s`.
  A harness or a grader reads it with the same tool the model has.
- **A protected write is refused, and that is a result too.** `write`
  and `edit` to a path a check restores say so and name the check. A
  command may still change such a file; the run restores it, and the
  result's `restored` list names every path it laid over, so the
  model learns its edit did not count.
- **Not definitive is said.** Where there is no maker (a local
  directory), `check` runs the same commands in place and the result
  says `definitive: false`. The machine is the same; the claim is
  weaker and stated.
- **Long runs.** With tasks, `check` is a task and the transition out
  of running(s) is the task's result. Without, the call returns when
  the run ends. There is no third form.
- **Output.** A result carries each command's output clipped to a
  bound, and the run's number. `check_output` (run, command, offset)
  reads the rest. A run older than the maker keeps is answered as
  expired; the result of `check` says how many runs are kept. Host
  paths are never in a result: the model cannot open them.
- **A second `check` while one runs** on the same place waits its turn;
  the result of each names its own snapshot.

## Machine 2: a peer's place

The behaviour: *a peer works in a copy of the place as it stood; its
work reaches the parent only when the parent brings it, and the parent
cannot read the copy.*

Two sessions, two views of one machine. The parent's:

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| none | `derive` | harness (parent session) | offered(t) | a ticket `t`, single use, and the snapshot taken |
| offered(t) | `make` with `t` | harness (new session) | working | to the child: its place statement, saying it is derived |
| offered(t) | the ticket's time passes, or `drop` t | place, harness | gone | - |
| working | the child session's `return` | harness (child) | held | to the child: the heads held, per repository |
| working | the child session's `abandon`, or its end unreturned | harness, place | gone | - |
| held | `bring` t | harness or model (parent session) | brought | the refs written, `refs/remotes/derived/<t>/…`, with the host's oids |
| brought | `bring` t again | same | brought | the same refs; nothing new |
| held, brought | `drop` t | harness (parent) | gone | the heads dropped |
| any but gone | the parent's place ends | place | gone | the parent's `return` result names the work dropped |
| any | `derived` | either (parent session) | same | each ticket: its state, and for held the heads |

- **The ticket is the only name.** The parent never learns the child's
  place id and has no tool that reads the child's tree. Isolation is
  not a rule the server checks on each call; there is no call to check.
- **The child's view is machine 0,** with one difference its statement
  states: `return` gives its work to the parent, not to the person.
- **Merging is not in the machine.** After `bring` the refs are in the
  parent's repository and merging is the model's own git, whose effect
  machine 1 then sees as a change of the tree.
- **`derive` is the harness's,** called when it creates a peer with
  `place: clone`. The model asks for a peer; it does not hold tickets
  before it has one. `bring` may be the model's: it moves no trust.
- **The child is never wider.** The limits and network are the
  parent's or narrower; `derive` refuses otherwise.

## Machine 3: a language server

The behaviour: *project code runs to analyse the project only when
starting it was allowed, and a query says plainly when there is no
server to answer.* One machine for each (ecosystem, directory) pair.

| State | Transition | By | Next | The result says |
| --- | --- | --- | --- | --- |
| off | a query or a changed file of the pair, and policy allows the start command | model | starting | the query waits for ready, within a bound |
| off | the same, and policy refuses or must ask and cannot | model | off | no server, the command that would start it, and why not |
| starting | the server answers `initialize` | place | ready | the query's answer |
| starting | the bound passes or the process ends | place | failed | what the server printed, clipped |
| ready | the process ends | place | starting, once; then failed | the next result that would have used it says it restarted, or that it failed |
| failed | `language_server` restart | model | starting | - |
| any | `language_server` status | either | same | each pair, its state, its command |
| any | the place ends | place | off | - |

- **Starting is a command under policy,** decided as `bash` with that
  argument list would be. There is no separate consent path.
- **The queries** (`definition`, `references`, `hover`, `symbols`,
  `rename`, `diagnostics`) are reads of a ready server. `rename`
  returns edits and applies none, so it is a read too.

## Machine 4: what the model knows of a file's diagnostics

The behaviour: *the model is told what its changes broke once, when it
would stop, and never the states in between.* One machine for each
file, kept by the language server client, which is the producer.

`told` is the list the model last received for the file; `now` is the
server's current list. A file with neither is not in the machine.

| State | Transition | By | Next | Reaches the model as |
| --- | --- | --- | --- | --- |
| level (`told` = `now`) | a publish with a different list | producer (internal) | owed | nothing yet |
| owed | a publish that makes `now` = `told` again | producer (internal) | level | nothing: the model never sees it |
| owed | the agent takes the source's event, at a run's start or when the model answers with no calls | producer | level | one `agenttool:event` for every owed file together |
| owed | `diagnostics` for the file or the place | model | level | the tool result |
| any | a change to the file not yet answered by the server | producer (internal) | same, marked unsettled | - |

- **One event, made when taken.** agentturn appends events and cannot
  replace a waiting one, and it refuses a source's ninth. So the client
  emits at most one event and holds the rest as state; the event's
  cursor is the client's state number. What is in the event is the
  owed set as it stands when the agent takes it.
- **Settled is in the item.** A file whose last change the server has
  not answered for (by document version when open; by a short quiet
  period when not) is named in the event and in the `diagnostics`
  result as unsettled, with what is known. It stays owed, so its
  settled list is delivered at the next taking. The model is never
  told a list is final when it is not.
- **Asking pays the debt.** A `diagnostics` result moves the files it
  covers to level, so the event at the stop does not repeat what the
  model just read.
- **For a client with no events** the same machine is served by
  attaching the owed set to the result of the server's own `write`,
  `edit` and command tools, after a bounded wait for the changed
  files' versions. The taking is the tool result; the states are the
  same.
- **What ends it.** An event is made only when a file is owed, and a
  file becomes owed only when its list changes. A run whose errors the
  model was told of and left stops.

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
   `check_status`, by snapshot comparison.
5. **`Derive` and `Bring` named places by id,** which a box session
   never shows and which would let a parent name a child (machine 2).
   Served through single-use tickets.
6. **The box has one place for each session and one lifecycle set,
   while `maker.Set` is served by nothing** (rule 3). Derived places
   are new sessions of the same box; `maker.Set` is removed or left
   for the harness-side client, decided when built.
7. **A diagnostics publish after the model's final answer** moves a
   file to owed with nothing to take it until the next input. This is
   the accepted limit of the first stage; the machine shows it as a
   state (owed, at rest), not as a loss.
8. **Unsettled was private to the client** (rule 2). It is now in the
   event and in the tool result.

## What is served, and to whom

| Tool | Machine | Model | Harness only |
| --- | --- | --- | --- |
| `make`, `return`, `abandon`, `sweep`, `discards` | 0 | | yes |
| `status` | 0 | yes | |
| `check`, `check_status`, `check_output` | 1 | yes | |
| `derive`, `drop` | 2 | | yes |
| `bring`, `derived` | 2 | yes | |
| `language_server` (status, restart) | 3 | yes | |
| `definition`, `references`, `hover`, `symbols`, `rename`, `diagnostics` | 3, 4 | yes | |

"Harness only" is a set the client does not put in the model's tool
list, as `make` and `return` are today.

## Order of building

1. workspace-mcp: `check`, `check_status`, `check_output` over
   `PlanRunner`, with checks named in the box config. Then the tickets:
   `derive`, `make` with a ticket, `bring`, `derived`, `drop`.
2. `agentecosystem`: the language server client with machines 3 and 4
   as its state, tested against a scripted server; then the tools and
   the source, local places first.
3. Stage 3 moves where checks are named, to `workspace.md` at the pin,
   and adds result readers. The machines do not change.

## Open

- Whether `bring` is the model's or the harness's.
- Whether `check_status` should also be attached to the result of
  `return`, so a harness sees "returned work that never passed".
- The ticket's lifetime before it is used.
- Whether a `diagnostics` call pays the debt, or only the event does.
