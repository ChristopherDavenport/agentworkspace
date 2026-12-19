# RFC 0001: Workspace Contract

Status: draft 0.5
Author: Christopher Davenport
Discussion: to be opened against this repository. The Go module at its
root is the reference binding; `Local` is the reference backend, and
`workspacetest` the reference conformance suite.

## Summary

A workspace is where an agent's tools act: a file tree under one root,
an environment, and processes that run there. It may be a directory on
the agent's machine, a container, or a runtime on another machine; a
tool written against the contract runs unchanged on any of them. The
contract has one required part, the **workspace** (names and
confinement, files, an environment, one-shot execution, a descriptor
the session records), and two optional ones: the **starter**, which
runs a process for longer than one call with pipes to it, and the
**server provider**, which offers MCP servers of its own by name.

This document states what the Go module already promises in its doc
comments and package docs, with the module as the reference binding
and its two wires, `remote` (HTTP) and `mcpworkspace` (MCP), as
bindings given against it. Draft 0.1 added no rule that the code or
its doc comments did not already state; draft 0.2 settles the issues
listed under [changes since draft 0.1](#changes-since-draft-01), and
draft 0.3 those under [changes since draft 0.2](#changes-since-draft-02),
the wires' half. Where an open issue will add or change a rule, the section
says so in an **Open** note naming the issue, and the rule is written
when that issue lands. Where the code and its doc comments disagree,
the disagreement is listed under [open questions](#19-open-questions)
rather than settled here.

## Motivation

The module's rules lived in three places: doc comments in
`workspace.go`, the "Rules the interface keeps" list in `AGENTS.md`,
and the package docs of `remote` and `mcpworkspace/wire`, which are the
two wire specifications. A second implementation, in Go or another
language, had to read all three and infer which sentences were
contract and which were the Go binding's choices. The sibling
libraries each have an RFC for that reason (agenttool's tool contract,
agentsession's session format, agentpolicy's policy rules); this one
did not.

The open issues make the gap concrete. How a bare program name is found
(#4), what an interrupted command returns (#5), what "everything it
started" covers (#32) and what a descriptor records (#3) are each a
rule another implementation must follow to interoperate, and without a
specification each would be settled in a Go doc comment.

## Goals

- **One contract, several placements.** A tool sees the same names,
  refusals, environment and process lifetimes whether the workspace is
  local, in a container or remote.
- **Confinement by name.** Every way a name can leave the root is
  refused the same way, for every operation.
- **Processes that do not outlive their owner.** Every way a process is
  ended ends what it started.
- **A record the session can compare.** The descriptor maps onto
  agentsession's `env` entry, member for member.
- **Wires that add nothing.** A binding over a wire carries the
  contract and refuses what it cannot carry; it does not invent
  behaviour.

## Non-goals

- **Isolation.** This contract confines names, not processes. A
  process a workspace runs reaches whatever its user can; what stands
  in front of it is the program's policy (see
  [isolation statement](#13-isolation-statement)).
- **Authentication.** The library is the capability layer; who a
  request is from is the program's to decide.
- **Tools.** The read, write, edit and shell tools a product builds
  over a workspace are agenttool tools, specified there.
- **Transport of the program's own MCP connection.** mcpworkspace rides
  a connection the program already has; dialling, redialling and
  authenticating it are the program's.

## 1. Terminology

The key words MUST, MUST NOT, SHOULD, SHOULD NOT and MAY are to be
interpreted as in RFC 2119.

- **Workspace**: a file tree under one root, an environment, one-shot
  execution and a descriptor, as [sections 2 to 6](#2-names-and-confinement)
  and [section 12](#12-descriptor) define.
- **Root**: the absolute path of the workspace's working directory as
  the workspace's own processes see it: the checkout on the agent's
  machine, `/workspace` in a container. It is what the model is told
  and what the session records as its `cwd`. A backend MUST give it
  absolute whenever it knows it. Where the serving side withholds it
  (remote, to a principal that may not read) the backend MUST give the
  **withheld** value, which is no path and which a caller can test for
  (the empty string in Go; a descriptor then writes no `cwd`), and
  MUST NOT give a partial path in its place: a caller that joins a
  name with the root, or compares two roots, must not get an answer
  that is wrong for some principals only (#36).
- **Name**: a path relative to the root, as [section 2](#2-names-and-confinement)
  defines.
- **Backend**: an implementation of the workspace: `Local`, a
  container, a client of a wire.
- **Binding**: a mapping of this contract onto a language or a wire.
- **Wire**: a binding that crosses a connection: remote (HTTP),
  mcpworkspace (MCP custom methods and resources), and tunnel (remote's
  wire over a WebSocket).
- **Serving side** and **client side**: the two ends of a wire. The
  serving side holds the workspace; the client side is a backend whose
  operations cross to it.
- **Starter**: a workspace that can also start a long-lived process
  ([section 7](#7-processes)).
- **Process**: a process a starter started, with pipes to it.
- **Owner**: what a started process lives no longer than: its handle's
  close, the context it was started under, its timeout, and the
  workspace's close.
- **Server provider**: a workspace, or a client of one, that offers MCP
  servers by name ([section 11](#11-servers-offered)).
- **Offering**: a server provider whose servers are commands in a
  starter, with the variables of each that hold secrets named.
- **Program**: the application that builds the workspace and decides
  what it is used for: an agent harness, a host serving a workspace.
- **Principal**: who a request on a wire is from, as the program's
  authenticator names it, with the scopes it holds.

## 2. Names and confinement

A **name** is valid when it is UTF-8, slash-separated, relative, and
has no empty, `.` or `..` element and no trailing slash; `.` alone is
the root. This is Go's `fs.ValidPath`. Turning a path the model wrote
into a name is the tool's, not the workspace's.

Every entry point that takes a name (open, stat, lstat, readlink,
readdir, read, write, remove) and a command's directory MUST refuse an
invalid name before it reaches the file system:

- a name that is absolute, or that cleans to `..` or to a path under
  it, **leaves** the workspace and is refused as *outside*;
- any other invalid name (`a/../b`, `./b`, `b/`, the empty name) is
  refused as *invalid*.

A valid name that leads out of the root through a symbolic link, at
any element, MUST be refused as *outside* for reads, writes, removes
and a command's directory alike, and nothing outside the root is read
or changed. A link that stays inside works. Where a link leads is read
through the workspace or not at all; it MUST NOT be followed on the
agent's machine. A backend MAY be configured with directories outside
the root that a link inside it may lead into (the Go binding's
`WithFollowLinks`, `Local`'s alone): such a link is followed as though
its target were inside, every act still confined to the root or to one
of those directories, and a link that leads anywhere else is still
refused as *outside*.

A workspace whose file system can tell a link from what it leads to
SHOULD offer lstat and readlink. One that cannot leaves a check that
must follow links unable to, and so asking; a binding says which it is
(remote's info route carries `links`).

No operation blocks on a FIFO or a device. Opening one MUST return, or
fail, at once, and what was opened MUST say what it is, so a caller
checks for a regular file. A read, a listing or a write of one is
refused.

### Error kinds

A refusal has one of these kinds, which every binding maps to and from
its own vocabulary so that a caller can test for the kind on either
side of a wire:

| Kind | Meaning | Go | remote code | mcpworkspace kind |
| --- | --- | --- | --- | --- |
| outside | the name leaves the workspace | `ErrOutside` | `outside` | `outside` |
| not-exist | nothing has the name | `fs.ErrNotExist` | `not_exist` | `notexist` |
| exist | something already has the name | `fs.ErrExist` | `exist` | `exist` |
| permission | the operation is not permitted | `fs.ErrPermission` | `permission` | `permission` |
| invalid | the name or argument is malformed | `fs.ErrInvalid` | `invalid` | `invalid` |
| unsupported | this workspace cannot do the operation | `errors.ErrUnsupported` | `unsupported` | `unsupported` |
| process-done | the process has exited | `os.ErrProcessDone` | `process_done` | `processdone` |
| closed | the workspace or the handle is closed | `fs.ErrClosed` | `closed` | `closed` |
| no-server | no server is offered by that name | `ErrNoServer` | `no_server` | `noserver` |
| cut-short | an Exec's command exited, but something it left running held its output open past the wait for it | `ErrCutShort`, which is `exec.ErrWaitDelay` too | `cut_short` | `cutshort` |

*outside* is matched before any other kind, since a link's refusal may
also read as another. Every binding over a wire MUST carry every kind
both ways, for every operation it carries, so a test for the kind holds
on the client side as on the serving side; a wire MAY add kinds of its
own (remote's `limit`, both wires' no-process), and a refusal of none
of these is *other*.

*cut-short* is the one kind that is not a refusal: it comes beside an
Exec's result, which holds the output so far and the command's status
([section 6](#6-exec)), never in place of one. It is in this table so
that every wire carries it, and maps it back, as it does the others.

A refusal's message is governed by [section 15](#15-security-considerations):
it names no path of the serving side's machine.

## 3. Files

The file operations are:

- **stat** a name, following links that stay inside; **lstat** and
  **readlink**, where offered, without following.
- **readdir**: a directory's entries, as lstat describes each, opened
  as a directory and without blocking, so a FIFO or a device in its
  place is refused at once.
- **open** and **read**: a regular file's content. A bounded read
  (Go's `Read(w, name, max)`) refuses a FIFO, a device, a directory and
  a file over its bound.
- **write**: create or replace a regular file with the given content
  and permission bits, creating the directories above it. A FIFO or a
  device at the name MUST be refused without blocking on it.
- **remove**: a file or an empty directory.

Every operation takes names as [section 2](#2-names-and-confinement)
says. A binding MAY carry a subset (mcpworkspace serves the reads
alone); one it does not carry is not offered, or refused as
*unsupported*.

## 4. Environment

A workspace has one **environment**: the list of `NAME=value` entries
every process in it starts with. It is what the workspace was
constructed with, and nothing else:

- an empty environment is empty, never the environment of the process
  that built the workspace;
- the environment a caller is given MUST be a copy: changing it changes
  nothing a later process starts with.

A workspace MUST report the environment it was given, and MUST start
its processes with it, adding nothing and removing nothing: not the
model provider's key, not a token, not a name that looks like a secret.
Keeping the program's own credentials out of a workspace is the
program's duty, done before it constructs the workspace, and a reader
of the environment MUST NOT take it as screened. A backend that offers
to remove entries does so only by an option the program names, and
reports what is left.

**A process's environment.** A process starts with the workspace's
environment with the command's entries ([section 5](#5-commands)) over
it, name by name. An entry's name is what comes before its first `=`.
An entry of the command replaces the workspace's entry of the same
name, and a later entry of either replaces an earlier one of the same
name. Each name MUST appear once in what the process receives, with
the last value given it; where in the list it appears is not part of
the contract. A backend MUST apply this rule itself rather than rely on
what its process API does with a repeated name, which differs between
systems. A binding over a wire passes the command's entries as given,
and the serving side's workspace applies the rule.

A binding over a wire tells the environment only to a principal that
may run commands (remote's `exec` scope); to any other it is empty.

## 5. Commands

A **command** is one process to run:

| Member | Meaning |
| --- | --- |
| args | argv; MUST NOT be empty, and an empty one is refused before anything starts |
| dir | a name of a directory, relative to the root; empty is the root. A dir that leaves the workspace, by name or through a link, is refused as *outside*; one that does not exist as *not-exist*, every workspace; one that exists but is not a directory MUST be refused as *invalid*, before anything runs, on every workspace |
| env | entries over the workspace's environment, name by name ([section 4](#4-environment)) |
| stdin | the bytes of standard input for Exec; none when absent. Start refuses it: a started process's input is its pipe |
| timeout | ends the process, and everything it started, after this long; zero is no limit but the owner's |
| stream | where the output the caller is not otherwise given goes as it arrives: for Exec, standard output and standard error interleaved; for Start, standard error. Absent discards it (Start) or keeps it in the result (Exec) |

The process runs at the root, or at dir, as the workspace's own
processes see it, with the workspace's environment and then the
command's.

**Argv resolution.** The program a command runs is found as POSIX
`execvp` finds it, over the process's own environment:

- When `args[0]` contains a `/`, it names the program, relative to dir
  when it is not absolute.
- When it contains none, it MUST be looked up in the `PATH` of the
  environment the process starts with (the workspace's, with the
  command's over it, [section 4](#4-environment)), as the workspace's
  own processes see the file system, and never in the `PATH` of the
  program that holds the workspace. Each entry is tried in order, and
  the first executable file of that name runs.
- Only absolute entries are searched. A relative entry, the empty one
  included, MUST be skipped, not resolved against dir: otherwise a file
  written into the workspace could stand in for a program (Go's
  `exec.ErrDot` refuses the same).
- With no `PATH`, a bare name is not found. A backend MUST NOT supply a
  default, since a container's default differs from the host's.
- The process gets `args[0]` as given, whatever the lookup found.

A command whose program is not found, by Exec or by Start, MUST be
refused with kind *not-exist* on every binding, before anything runs.
The refusal names the program as given, and no path of the serving
side's machine. That holds for a bare name no `PATH` entry has and for
a name with a slash that names nothing. A binding over a wire carries
the kind, and its client adds the program's name to the refusal
([section 15](#15-security-considerations)). *not-exist* is also a
`dir` that does not exist, so a caller that gave no dir can read it as
the program's.

`workspacetest` holds it: `Run` runs a bare name found only on the
command's `PATH`, and refuses a program not found, bare or by a path,
as *not-exist* naming it, as `RunStarter` does for Start; and
`RunStarter`, over a workspace with no `PATH`, finds nothing for a bare
name, an empty `PATH` or a relative entry, and runs a name with a slash
relative to dir.

## 6. Exec

Exec runs one command to completion in a fresh process and returns how
it ended:

| Member | Meaning |
| --- | --- |
| stdout, stderr | what the process wrote, each in full, when the command had no stream; empty when it had one |
| exit status | the process's status; −1 when a signal ended it, or its timeout or the caller's context did |
| timed out | the command's timeout ended it |
| interrupted | the end of the caller's context ended it; the result comes beside the context's error |

- An exit status other than zero is a result, not an error.
- When the command's timeout ends it, Exec MUST end the command and
  everything it started ([section 8](#8-ending-a-process)), and MUST
  return a result with exit status −1 and *timed out* set, not an
  error.
- When the caller's context ends while the command runs, Exec MUST end
  the command and everything it started in the same way, and MUST
  return a result beside the context's error: the output collected
  until the command ended, exit status −1 and *interrupted* set. A
  context that ends after the command itself exited, while a child it
  left still holds its output open, interrupts nothing: the result
  keeps the command's own exit status. With a
  stream, the output went to the stream as it came, and the result
  keeps none, as when the command runs to its end. A caller that
  interrupts a command still learns what it printed, which a build or a
  test run has often said by then.
- When the command exits but a process it left running still holds its
  output open past the backend's wait for that output, Exec MUST
  return the output collected so far, and the command's own exit
  status, with an error of kind *cut-short*, whatever that status, and
  every wire MUST carry that kind both ways. It is not *other*: the
  command ran to its end, and a caller that started a background job
  (`cmd &`) gets what came before it. The reference binding's wait is
  two seconds past the command's exit; mcpworkspace's composed Exec
  ends a background job in the command's group as the command exits,
  as [section 8](#8-ending-a-process) ends a started process's, so only
  one that left the group holds the output there. remote's reply
  carries the kind beside the output in one frame.
- What an Exec's command left running when it exited MUST end at the
  workspace's close at the latest, by the ladder and as far as the
  backend's reach goes ([section 8](#8-ending-a-process)), wherever the
  backend can still tell the command's group once the command has
  exited (a process table to check its ID against, or a group it ends
  whole, such as a container's). A backend that cannot MUST NOT signal
  the group's ID, as [section 8](#8-ending-a-process) says, and states
  the gap; its reach is then *group*, and the conformance table skips
  the case for it when the leftover outlives the close. A backend
  MAY end it sooner, and a caller MUST NOT rely on it running past the
  Exec's return. `Local` remembers the group, and the descendants it
  found, of each Exec whose command left something running, looks again
  at each while it runs, and its close ends them, waiting through the
  ladder (at least a grace after `cmd &`, which ignores INT); where it
  reads no process table it cannot, as [section 8](#8-ending-a-process)
  says. An Exec still running at the close ends what it left as it
  returns. mcpworkspace's composed Exec ends a leftover in the
  command's group at its return, as its start's process ends; remote's
  Exec belongs to no session, so what it leaves lives until the program
  closes the served workspace, whose close ends it.
- When the caller's context has ended before the command runs, Exec
  returns the context's error, runs nothing, and gives no result.
- A command that cannot start (no args, a refused dir, a program not
  found) is an error, and nothing runs.

A binding over a wire MUST deliver an interrupted command's output to
the client, so its cancellation is a message, not a dropped connection:
the client names the command when it sends it, sends a cancel by that
name when its context ends, and reads on until the outcome, which
carries the output so far with *interrupted* set. The serving side
MUST NOT run a cancel's command to its end, and MUST let a client that
hangs up instead end the command as a cancel does; the output is then
lost with the connection. A client MAY hang up when the cancel is
refused or its outcome is late, past the ladder's two graces and the
grace for output ([section 8](#8-ending-a-process)). A name is the
principal's: another principal's cancel ends nothing. remote's exec
carries a key, its reply's header is sent once the key is taken, and
`POST /v1/exec/{key}/cancel` is the cancel (#5); `workspacetest.Run`
checks the kept output on every backend, remote and tunnel among them.

**Exec over a process carrier.** A binding whose wire carries
processes but no Exec MAY compose Exec from a start, the pipes, a
cancel and a wait, and MUST then give what a native Exec gives: the
command's stdin written and its input closed, its output in full or to
the stream, the timeout's and the interrupt's results as above (the
interrupt a cancel, the ladder from INT, with the output read to its
end after it), and a stream whose write fails ending the command. With
a stream, a carrier that moves standard output and standard error apart
keeps each in its order, and the two in the order they arrive. The
mcpworkspace client's Exec is such a composition (#33);
`workspacetest.RunExec` holds it to the Exec table.

## 7. Processes

Starting is optional. A workspace that only stores files, or a runtime
whose API runs one command at a time, is still a workspace; a caller
asks whether it is a starter, and a start on one that is not is refused
as *unsupported*.

**Start** starts a command and returns at once. It MUST refuse a
command with stdin, and MUST refuse a start whose context has already
ended, with the context's error, before anything runs. A started
process has:

- **standard input**, a pipe; closing it is end of file for the
  process;
- **standard output**, a pipe, which reaches end of file once the
  process and everything it started have closed it;
- **standard error**, to the command's stream, or nowhere;
- **wait**, which waits for the exit and returns the status (−1 if a
  signal ended it) and an error: the owner's (the context's) when the
  context or the timeout ended it, otherwise none unless waiting itself
  failed. An exit status other than zero is not an error. Wait MAY be
  called any number of times and MUST return the same each time;
- **signal**, which sends a signal to the process and everything it
  started, and is *process-done* once it has exited;
- **close** ([section 8](#8-ending-a-process)).

A process's operations MUST be safe to use at once: one reader of its
output, one writer of its input and one waiter. A caller that is done
with a process closes it, even after it exited.

**Signals.** A signal is named on a wire by its POSIX name without the
`SIG` prefix. Every starter, and every binding that carries one, MUST
carry the **required set**, `INT`, `TERM`, `KILL` and `HUP`: the ladder
of [section 8](#8-ending-a-process) is the first three, and `HUP` is a
terminal's hang-up, which a caller sends a process that should reload
or end. The **named set** is the required set and `QUIT USR1 USR2 PIPE
ALRM CONT STOP TSTP WINCH`; a binding SHOULD carry it whole, and MUST
use these names for any of it that it carries. A signal a starter or a
binding does not carry MUST be refused as *unsupported*, and nothing is
sent: never another signal in its place, and never a number, which
differs between systems (`USR1` is 10 on Linux and 30 on macOS).
remote and mcpworkspace carry the named set; `Local` carries whatever
signal its system has, and refuses one that is not a system signal.
`workspacetest.RunStarter` sends each of the required set and checks
a signal no starter carries is refused as *unsupported*.

**Terminal.** A command started with a **terminal** of a given size
(rows and columns) runs with a pseudo-terminal of that size as its
controlling terminal, in a session of its own. Its standard input is
the terminal's input and its standard output the terminal's output,
standard error merged into it; what is written is echoed as the
terminal echoes it, and lines end as the terminal ends them (`\r\n`).
Closing its input sends the terminal's end of file (`^D`). A
**resize** changes the size, and the system sends the terminal's
foreground group `WINCH`; a resize of a process with no terminal is
refused as *unsupported*. A stream beside a terminal is refused as
*invalid*, since standard error is in the output, and Exec refuses a
terminal as *unsupported*, since it gives the two apart. A backend
that cannot give a terminal MUST refuse the start as *unsupported*,
and MUST NOT run the command on pipes instead (#29). Over remote it is
the start's `terminal {rows, cols}` and `POST …/processes/{p}/resize`;
over mcpworkspace, `process.start {…, terminal}` and `process.resize`.
The reference binding gives one on Linux (`/dev/ptmx`) and refuses
elsewhere; `workspacetest.RunStarter`'s `Terminal` case checks the
size, the merge, the resize and the refusals, and is skipped where the
start is refused. A persistent shell over a terminal is a tool, not
this contract's.

## 8. Ending a process

A started process lives no longer than its owner. Each of these MUST
end it and everything it started:

- its **close**;
- the end of the **context** it was started under;
- the command's **timeout**;
- the workspace's **close**.

When the process exits by itself, what it started MUST go with it.
What an Exec's command left running when it exited ends at the
workspace's close at the latest, by the same ladder, where the backend
can still tell the command's group ([section 6](#6-exec)). A backend that remembers such a group past its leader's exit
MUST signal it by its ID only while a process it remembered as a
member still holds that ID, since once they are gone another group may
have taken it, and SHOULD look again while the group runs, so a member
started since is remembered. A backend that cannot tell (no process
table) MUST NOT signal the ID, and what an Exec left then outlives the
close: this is a gap of such a backend, not a rule it meets, and
[section 6](#6-exec) does not hold it to the rule. `Local` looks every
250 ms on Linux while `/proc` is its own, one read of the table for
every group it keeps, so a member whose
finders all exit within one look of its start escapes the close; on
macOS, or with a `/proc` not its own, it keeps nothing and ends nothing
an Exec left. Pinning the group's ID by leaving its leader unreaped
until the close (a `waitid` with `WNOWAIT`) would close both gaps; it
is not done.

**The ladder.** Every way a process is ended (its close, the end of its
context, its timeout, the workspace's close, and an Exec's context or
timeout, [section 6](#6-exec)) MUST send the same signals, in this
order, to the process and everything it started, and stop once the
process has exited:

1. INT;
2. a grace later, TERM;
3. a grace after that, KILL.

When the process exits partway, what it started that is still running
is killed at once. The grace is the backend's; the reference binding's
is two seconds at each step (`internal/lifetime.Grace`), and
`workspacetest` checks against the same value.

**Close** first closes the process's input and gives it a grace to
exit, as the MCP stdio transport's shutdown asks, and then climbs the
ladder. It returns once the process has exited, and MAY be called more
than once. The end of the context and the timeout are interrupts, not a
shutdown, and begin at the ladder's first step.

The ladder is the same for all of them so that a program behaves one
way however it is stopped. INT comes first because it is the interrupt
a terminal's user sends to a foreground job, and the end of a call's
context is the user's interrupt (agenttool RFC 0001, stopping a call);
a program that buffers its output or prints a summary writes it on INT,
which is what an interrupted Exec returns. TERM follows because a job a
non-interactive shell started in the background ignores INT (POSIX has
it ignore INT and QUIT) but not TERM, and because the MCP stdio shutdown
names TERM, so a server or a background job gets its chance to clean up
before KILL. A process that ignores both is killed two graces after the
ladder begins.

**Everything it started.** Ending a process MUST end every process it
started, directly or through others, whatever process group or session
it moved to (by `setsid` or `setpgid`, or a shell's job control): each
step of the ladder reaches them as it reaches the process. Not every
backend can find them all, so each MUST state its **reach**, how far
its end of a process goes:

| Reach | What an end reaches |
| --- | --- |
| `group` | the process's group alone; a descendant that left it outlives the end |
| `descendants` | the group, and every descendant found through parent links when a signal is sent, whatever its group or session; one whose parent exited before any signal was sent has been given to another parent, and is not found |
| `all` | every descendant, orphaned or not, as a backend that ends a PID namespace or a cgroup whole reaches |

A caller MUST NOT take a backend that states no reach to reach `all`.
A container backend reaches `all` by ending its instance's PID
namespace. A binding over a wire MUST tell the client the serving
side's reach, as the served workspace states it, and its client states
that reach and no other: remote's info route carries `reach`, and
mcpworkspace's `process.info` does. A client states none when the
server says none, or a value it does not know. What a client was told
is the reach when it asked; a served workspace whose reach changes
(the reference binding's, when `/proc` is not its own) is asked
again by asking again.

A backend that walks a process table to find descendants MUST NOT
signal the program's own process or group. It SHOULD send a descendant
that leads a group of its own the signal by that group, so what it
started there goes too. It SHOULD remember every descendant it found,
the members of the process's own group among them, with something that
tells a reused process ID apart, such as its start time, and look again
for each at every later signal: a member that leaves the group after a
walk, and whose parent then exits, is found by nothing else. One a walk
cannot read is kept, not forgotten, and found again by its start time.
After the kill it SHOULD walk again and kill anything it found that
still runs, for a bounded while, so that one a read missed or a signal
did not reach is not left behind. Its reach
is what its table gives at the time it is asked: one that cannot read
a table of its own processes (none mounted, an empty one, another PID
namespace's) reaches the group alone, and says so.
Before the last step it SHOULD stop what it found and walk again until
a walk finds nothing new, so that no descendant forks a child the kill
would miss: a child whose parent is killed first is given to another
parent, and found no more.

The reference binding's reach is `descendants` on Linux while `/proc`
is its own, which it checks at each call by `/proc/self` naming its
process ID, and `group` when it is not. Before each signal, `Local`
walks `/proc` by parent links from the process, its group's members and
what it found before, remembers each descendant, member or not, with
its start time, stops them all before it kills them, and walks again
after the kill, killing anything still running, for up to 200 ms.
Every walk reads `/proc` before it signals, so a descendant that exits
in between can have its ID taken by another process, which then gets
the signal:
the start time is checked at the read, not at the send. For an INT or
a TERM that window remains, and an unrelated process can get the
signal. For the stop, `Local` reads each stopped process's start time
again once the stops are sent and continues any that no longer
matches, so an unrelated process is held stopped only for that moment;
the KILL that follows reaches only what is stopped and still matches,
which cannot exit and give up its ID unless something else kills it.
On macOS it is `group`: `Local` does not read that system's process table
(`sysctl kern.proc`), so a descendant that left the group outlives the
end there. On both, a descendant whose parent exited before any signal
was sent (a daemon's double fork, a job its shell left) is not found.
A remote client states the reach the info route gave at Dial, and an
mcpworkspace program the reach `process.info` gives
(`mcpworkspace.ProcessInfo`, put in `Conn.Reach`).

## 9. Ports

Connecting is optional, as starting is. **connect(port)** opens one
bidirectional byte stream to TCP `port` (1 to 65535; any other is
*invalid*) on the workspace's loopback, as its own processes reach it:
what is written is sent to the port, a **half-close** ends what is
sent (the port reads end of file, and the stream may still be read),
what the port sends is read, and **close** ends the stream. The
workspace's close ends every stream it opened. A port nothing listens
on is refused, and a workspace that cannot connect refuses as
*unsupported* (#31).

Connecting is as much power as running a command (a server in the
workspace may take requests no tool would make), so a wire grants it
with the scope that grants commands: remote's `exec`.

A binding over a wire carries a stream natively, as a process of the
session that the connect starts: its input is what is sent and the
input's close the half-close, its output what is received, and the
process's close the stream's. remote's is `POST
/v1/sessions/{s}/connect {port, key} → {id}`, then the process routes;
mcpworkspace's is `process.connect {port} → {id}`, then the process
methods. A backend with no native carrier MAY relay a stream through a
started process (bash's `/dev/tcp`, or a program it ships) as a
fallback binding of its own; the contract does not require bash, and a
relay is not a native carrier.

A **forwarder** exposes a port on the agent's machine: it MUST bind the
loopback alone, never another address, and opens one stream per
connection it accepts, copying both ways. It is a binding helper over
connect, not a wire operation.

The reference binding's `Local.Connect` dials `127.0.0.1`, then `::1`;
`Forward(ctx, ws, port)` is the forwarder, on `127.0.0.1` and a port
the system picks. `workspacetest.Run`'s `Connect` case checks a
stream, its half-close, the forwarder's address and the refusals, on a
port it listens on in the test's own loopback, so it holds for a
backend whose loopback is the test's; it is skipped for a workspace
that is no connector.

## 10. Roots

A workspace has exactly one root, and every name and every command's
dir is relative to it. The name *named roots* is reserved.

Open: #34 will settle whether a workspace may have further named roots
(as ACP's `additionalDirectories` asks), how a name selects one, what a
process sees of each, and how the session records them; the session
side is agentsession RFC 0001's to decide first.

## 11. Servers offered

Offering servers is optional. A **server provider** offers MCP servers
of its own, each a stdio server it starts by name: one installed in a
container's image, one a host runs beside a sandbox. A client of a
workspace elsewhere may be a server provider without being a
workspace.

**Names.** A server's name is one to 32 lowercase ASCII letters,
digits and inner hyphens, beginning and ending with a letter or a
digit (`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`). It has no underscore,
so a program can prefix a server's tools with its name and a separator
of underscores (`mcp__<name>__<tool>`) without two servers' tools
running together.

**List.** The provider lists the servers it offers, each a name, an
optional description for a person choosing among them and the secrets
mark below, in a stable order.

**Start.** Starting a server by name returns at once, as Start does,
with the same lifetime ([section 8](#8-ending-a-process)): its close,
the end of its context and the provider's close each end it and
everything it started. Its standard input and output carry the MCP
stream; its standard error goes to the caller's writer, or nowhere. A
name the provider does not offer, a name that is not valid among them,
MUST be refused as *no-server* on every binding.

**Choice.** Which of the servers a session uses is the program's to
decide. A workspace offering a server does not make the program
connect to it.

**One interface.** An MCP server's interface is the same wherever it
runs (at the control, at a URL, or in the workspace, as a command or
offered) and over whichever wire reaches it. No binding adds to, drops
or rewrites what the server says, but for the redaction below.

**Secrets.** An offering names, for each server, the variables of its
environment whose values are secrets. Their names and values MUST NOT
be told to a client: a listing carries name and description alone. An
offering that names secrets MUST read the server's standard output and
standard error through a redacting filter, and MUST refuse to offer
the server when it has none, or when a named secret is not set exactly
once, or is set to the empty string. The filter runs where the server
is started, on the serving side of any wire, so no secret crosses one.
A filter that fails fails closed: the start fails, standard output's
read fails, or standard error is cut after a notice; output is never
passed on unread by the filter.

The filter covers the server's own output and nothing else. A client
that may run commands as the server's user can read a running server's
environment; a client that may write the workspace can change the
server's code, configuration or `PATH` and have it print a secret in an
encoding no filter knows. A server that holds secrets SHOULD therefore
be offered only to a client that may neither run commands in the
workspace nor write it: remote's `servers` scope alone, or a workspace
that runs and writes nothing for that client.

**The secrets mark.** A listed server carries `secrets: true` when the
offering gives it any secret; no name or value crosses with it. The
mark informs a listing and no more: a listing is the workspace's own
word ([section 13](#13-isolation-statement)), so a client MAY show the
mark, and MUST NOT take its absence as a statement that a server holds
none (#23). Both wires' listings carry it (remote's `GET /v1/servers`,
mcpworkspace's `servers.list`), and `workspacetest.RunServerProvider`
checks a server given a secret is marked and one given none is not.

## 12. Descriptor

A **descriptor** is what the session records about a workspace, in
agentsession RFC 0001's `env` entry (draft 0.14 and later):

| Descriptor | agentsession `env` | Meaning |
| --- | --- | --- |
| kind | `workspace.kind` | `local`, `container` or `remote`; closed |
| ref | `workspace.ref` | what the file system was made from or is reached by: a container's image digest, a remote's endpoint; absent for `local` |
| host | `workspace.host` | the machine the file system is on |
| instance | `workspace.instance` | the file system among those kind, ref and host describe: a container's or a sandbox's ID |
| root | `cwd` | the root |

The descriptor is a fact about placement, recorded so that a session
resumed against another file system records a substitution. It MUST
carry, in these members, every fact that tells its file system from
another the session could be resumed against; ref, host and instance
are strings, opaque to a reader, which compares them exactly, and an
empty one is not written. The machine and the instance MUST NOT be
written into ref.

- A `local` workspace MUST set host to a name that tells this machine
  from the others a session may be resumed on, and MUST NOT set ref.
  Its instance is absent: the root on that host is the file system.
- A `container` workspace MUST set ref to the image digest, a digest
  rather than a tag, and instance to the running instance, since a
  restart from the same image is another file system; and host when
  its runtime is not on the agent's machine.
- A `remote` client records `kind: remote` and the base URL with no
  userinfo, query or fragment as ref, and the served root. It keeps the
  served workspace's own descriptor beside it (Go's `Served`), with that
  workspace's host and instance, and never puts a credential in either.
- A tunnel's client records `kind: remote` and
  `http://<name>.tunnel.invalid` as ref, a host that resolves nowhere.

What host holds is the binding's choice, as long as it tells the
machines apart and is never empty. The reference binding's `Local`
uses the system's host name, which two machines can share (two laptops
of one model), and lets the program name the machine instead
(`WithHost`, which refuses an empty name). Where the system gives no
host name, it uses `machine-` and 16 hex digits of a SHA-256 of a label
and the machine ID (the first of `/etc/machine-id`, `/run/machine-id`
and D-Bus's that is not empty), never the ID itself, and `localhost`
where there is no machine ID either. A host name
lands in session files that a program may publish, so a redactor
SHOULD know the member.

Over remote, a principal without `read` is told the served descriptor
without its host and with its root withheld.

A descriptor's members are fixed for the workspace's life: asking
twice gives the same answer, and a binding MAY cache it.

Open: #30, a container backend, records the image digest as ref and
the running instance as instance, and ends its instance at close.

## 13. Isolation statement

Nothing a workspace reports about itself (its descriptor, a server
listing, a wire's info route) is a statement of isolation. Only the
host that enforces isolation can make one. A program MUST NOT relax
its policy on a workspace's own word. Confinement in this contract is
confinement of names ([section 2](#2-names-and-confinement)); a process
a workspace runs is not confined by it, and `Local`'s processes reach
whatever the user can.

The consumers of an isolation statement are agenttool RFC 0001's
*confined* property and agentpolicy RFC 0001 §Confinement. The
[place statement](#place-statement) below says what a host says about
the place where a workspace's tools act, an offered server's isolation
included (#9). No listing carries an isolation statement.

The MUST above covers statements about the place: its isolation,
network, files, secrets, limits, ecosystems, toolchains, notes and project text. A
tool fact the person chose to trust, such as a tool set's own identity
and version, is a separate rule, and this MUST does not decide it.

### Place statement

The place statement is a JSON object describing the place where a
workspace's tools act. An offering carries it as the MCP resource
`workspace:///place` (`PlaceURI` in the Go binding), and a client renders
it for the model, so the same place reads the same to every model. This
module's own bindings (`remote`, `mcpworkspace`) do not serve it; an MCP
offering of a workspace's tools serves it beside its tools.

Every member is optional. An absent member says nothing: a reader MUST
NOT take it as a statement that the place has none of that. A member is
an object carrying its `source`; a list member carries a `source` on
each item.

#### Members

| Member | Source | Holds |
| --- | --- | --- |
| `isolation` | made | `runtime`, one of `runsc`, `kata`, `runc` or `none`; `user`; `reach`, how far the place's process ends reach ([section 8](#8-ending-a-process)), absent when none is stated |
| `network` | made | `mode`, one of `none`, `allow` with `hosts` (a list of host names), or `host` (the user's own network) |
| `files` | made | `mounts`, each with `path` (absolute and clean), `access` (`rw`, `ro` or `overlay`) and `role` (`project`, `cache`, `state` or `tmp`) |
| `secrets` | made | `names`: variable names only, never values |
| `limits` | made | `cpus`, `memory_bytes` and `pids` |
| `ecosystems` | made, observed or declared | a list; each entry has `name`, `detected` (how it was detected), `caches` (each with `path`, `access` and `warm`), `env` (the variable names it sets), `offline` and `after_fetch` (the step to take after a fetch) |
| `toolchains` | observed | a list; each entry has `name` and `version` |
| `notes` | made or declared | a list; each entry has `text`, a short note from the maker's or the project's config |
| `project_text` | declared | a list of at most 16 entries; each has `path` (the file's path in the project: relative, clean, at most 256 bytes), `text` (text the project wrote for whoever works in it, as the reader cleaned it: valid UTF-8, non-empty, at most 4096 bytes, no control characters but newline and tab, no bidirectional controls; at most 16384 bytes over all entries) and `clipped` (the reader left some out). It is data to read, never the place's own words, and it relaxes nothing |

#### Sources

Each fact has one source, which says who knows it:

- **made**: whoever built the place knows it, from what it built the
  place with: the runtime, the mounts, the network mode, the secret
  names, the limits, and the ecosystem variables and caches given.
- **observed**: the offering knows it by looking from inside the place
  at start: the toolchains on its path and their versions, and whether
  each cache is warm.
- **declared**: the project declares it: the ecosystems detected from
  its manifests, and the notes in its config.

A cache's `warm` flag is observed, whatever the source of its ecosystem,
so a made statement MUST NOT carry it.

#### Trust

Only a made statement from the party that built the place may relax a
program's policy. That party is either the harness that built the place,
which writes the made part from what it built, or a maker the person
configured, which sends its made statement from outside the place. Every
other statement only informs the model: the observed and declared
members, and any made member that arrives over the place's own wire. The
place resource is written inside the place, so its source labels are the
place's own word.

A program that combines the maker's statement with the place's own
statement, the merge it acts on, takes every made member from the
maker's statement alone. The place's observed and declared items go
beside them: an ecosystem of the same name as a made one stands next to
it with its own fields and warm flags, and never fills the made entry.
Of the place's items, one that is invalid on its own is dropped, and a
made item of the place's is dropped, so no item of the place makes the
merged statement invalid or changes what the maker's statement says.

#### Validity and unknown members

A statement is invalid when any of these holds:

- a value is outside its member's enumeration: `runtime` is `runsc`,
  `kata`, `runc` or `none`; `reach`, where present, is `group`,
  `descendants` or `all`; `mode` is `none`, `allow` or `host`; a mount's
  or a cache's `access` is `rw`, `ro` or `overlay`; a mount's `role` is
  `project`, `cache`, `state` or `tmp`;
- a member or item carries a source it may not have (`isolation`,
  `network`, `files`, `secrets` and `limits` are made; `toolchains` are
  observed; `notes` are made or declared; `project_text` is declared; `ecosystems` may be any of the
  three);
- a `network` of mode `none` or `host` names hosts, or mode `allow`
  names none, or a host name is empty;
- a mount path, or an ecosystem cache's `path`, is not absolute and
  clean (`path.Clean` returns it unchanged);
- a name in `secrets`, or in an ecosystem's `env`, is not an environment
  variable name (`^[A-Za-z_][A-Za-z0-9_]*$`);
- a `limits` value is negative: `cpus`, `memory_bytes` or `pids`;
- a cache is `warm` in a made ecosystem (see [Sources](#sources));
- two `ecosystems` have the same name and source, or two `toolchains`
  have the same name and source (a made ecosystem and an observed or
  declared one of the same name are not duplicates, and may stand
  together);
- an ecosystem has no `name`, a toolchain has no `name` or no
  `version`, or a note has no `text`.

A reader MUST NOT rely on an invalid statement.

A reader MUST ignore a member, or a key within a member, that it does
not know, and MUST NOT refuse the statement for it. A later draft may add
members this way.

#### Example

```json
{
  "isolation": {
    "source": "made",
    "runtime": "runsc",
    "user": "1000:1000",
    "reach": "descendants"
  },
  "network": {
    "source": "made",
    "mode": "allow",
    "hosts": ["proxy.golang.org", "registry.npmjs.org"]
  },
  "files": {
    "source": "made",
    "mounts": [
      {"path": "/work", "access": "rw", "role": "project"},
      {"path": "/home/dev/.cache/go-build", "access": "rw", "role": "cache"},
      {"path": "/tmp", "access": "rw", "role": "tmp"}
    ]
  },
  "secrets": {
    "source": "made",
    "names": ["NPM_TOKEN"]
  },
  "limits": {
    "source": "made",
    "cpus": 2,
    "memory_bytes": 4294967296,
    "pids": 512
  },
  "ecosystems": [
    {
      "name": "go",
      "source": "declared",
      "detected": "go.mod",
      "caches": [
        {"path": "/home/dev/go/pkg/mod", "access": "ro", "warm": true}
      ],
      "env": ["GOFLAGS", "GOMODCACHE"],
      "after_fetch": "go mod download"
    }
  ],
  "toolchains": [
    {"source": "observed", "name": "go", "version": "1.26.12"}
  ],
  "notes": [
    {"source": "made", "text": "Module downloads go through the proxy."}
  ]
}
```

## 14. Bindings

### Go

The root module is the reference binding.

| Contract | Go |
| --- | --- |
| workspace | `Workspace` interface |
| root | `Workspace.Root()` |
| names | `fs.ValidPath` names; `ErrOutside` |
| files: stat, lstat, readlink, readdir, open | `Workspace.FS()` → `fs.FS`; `fs.StatFS`, `fs.ReadDirFS`, `fs.ReadLinkFS` where offered |
| bounded read | `Read(w, name, max)` |
| write, remove | `Workspace.WriteFile(ctx, name, data, perm)`, `Workspace.Remove(ctx, name)` |
| environment | `Workspace.Env()`, a copy |
| command | `Command{Args, Dir, Env, Stdin, Timeout, Stream, Terminal}`; `TerminalSize{Rows, Cols}` |
| exec | `Workspace.Exec(ctx, cmd)` → `*Output{Stdout, Stderr, ExitCode, TimedOut, Interrupted}`, beside `ctx.Err()` when interrupted |
| descriptor | `Workspace.Descriptor()` → `Descriptor{Kind, Ref, Host, Instance, Root}`; `KindLocal`, `KindContainer`, `KindRemote` |
| close | `Workspace.Close()` |
| starter | `Starter` interface; `Start(ctx, ws, cmd)` refuses a non-starter with `errors.ErrUnsupported` |
| process | `Process{Stdin, Stdout, Wait, Signal, Close}`; `Resizer`, `Resize(p, size)` for a terminal's |
| reach | `ReachOf(ws)` → `Reach`: `ReachGroup`, `ReachDescendants`, `ReachAll`, or `""` when the workspace states none; a workspace states it with a `Reach()` method |
| owner's context | the `ctx` given to `Start` or `StartServer` |
| server provider | `ServerProvider{Servers, StartServer}`, `Server{Name, Description, Secrets}`, `ValidServerName`, `ErrNoServer` |
| offering | `Offer(ws, servers, opts...)` → `*Offering`; `OfferedServer{Server, Command, Secrets}`; `WithOutputFilter(OutputFilter)`; `ErrOutputFilter` |
| connect | `Connector{Connect(ctx, port)}` → `PortConn{Read, Write, CloseWrite, Close}`; `Connect(ctx, ws, port)` refuses a non-connector with `errors.ErrUnsupported`; `Forward(ctx, ws, port)` → a loopback `net.Listener` |
| reference backend | `NewLocal(dir, env, opts...)` → `*Local`, over an `os.Root`; `WithHost(name)`; Unix (Linux and macOS) |

### mcpworkspace

mcpworkspace carries a workspace's processes, its offered servers and
a read-only view of its files over an MCP connection the program
already has. Its protocol is package `mcpworkspace/wire`, which imports
the standard library alone.

| Contract | mcpworkspace |
| --- | --- |
| start | `agentworkspace/process.start {args, dir?, env?, timeoutMs?, stderr?, terminal?} → {id}` |
| resize | `process.resize {id, rows, cols} → {}` |
| standard input | `process.write {id, data}`, at most `MaxWriteBytes` (1 MiB) each; `process.closeStdin {id}` |
| standard output, standard error | `process.read {id, fd: 1\|2, max?} → {data?, eof?}`, a long poll, at most `MaxReadBytes` (64 KiB) |
| signal | `process.signal {id, signal} → {done?}`, a name of the named set ([section 7](#7-processes)) |
| wait | `process.wait {id} → {status, ended?, error?}` |
| close | `process.close {id} → {status, ended?, error?, stderr?}` |
| cancel (the owner's context ended) | `process.cancel {id} → {}`: the ladder from INT, input left open, the process left to read and wait on |
| reach, bounds | `process.info {} → {reach?, bounds}` |
| connect | `process.connect {port} → {id}`, then the process methods: write, closeStdin (the half-close), read fd 1, close |
| owner | the MCP session: each session has its own process table, at most `MaxProcesses` (32) open; its end ends them |
| list servers | `agentworkspace/servers.list {} → {servers: [{name, description?, secrets?}]}` |
| start a server | `agentworkspace/servers.start {name, stderr?} → {id}`, a process of the session; not offered is JSON-RPC error `-32010` |
| files | resource template `agentworkspace:///{op}{?path}`, op `stat`, `lstat`, `readdir`, `readlink` or `read`; at most `MaxFileBytes` (1 MiB) a read and `MaxDirEntries` (10000) a listing |
| error kinds | a file's in its reply's `error {kind, message}`; a method's as JSON-RPC error `-32011` (`-32010` for no-server) with data `{kind}`: every kind of [section 2](#error-kinds), `noprocess` and `other` |

The process and server methods are custom JSON-RPC methods, never
tools: a tool would be offered to the model of any harness connected
to the server, and starting a process is arbitrary execution. A server
offering no servers need not answer the server methods; a client takes
*method not found* as none offered.

It does not carry write, remove, the environment, the root or the
descriptor. Its client side is a starter's Start, Exec composed over
the process methods ([section 6](#6-exec)), and a read-only file
system, not a workspace.

### remote

remote carries a whole workspace over HTTP. Every route is under `/v1`
of a base URL; its package doc is the route table, which this section
does not repeat. In summary:

| Contract | remote | Scope |
| --- | --- | --- |
| root, descriptor, bounds, reach, environment | `GET /v1/info` | `read` or `servers`; environment only with `exec` |
| files | `GET /v1/fs/{stat,lstat,readlink,readdir,file}?path=N` | `read` |
| write, remove | `PUT`, `DELETE /v1/fs/file?path=N` | `write` |
| exec | `POST /v1/exec {…, key}`, NDJSON frames back: `{"data"}` for the stream, then one `{"output"}` or `{"error"}`; `output.interrupted` for a cancelled one; `{"output", "error": {"code": "cut_short"}}` in one frame for output held past the wait | `exec` |
| cancel an exec | `POST /v1/exec/{key}/cancel`, the principal's own key | `exec` |
| list servers | `GET /v1/servers` | `servers` |
| owner | a session, `POST /v1/sessions`, renewed on a lease; its lapse or close ends every process in it | `exec` or `servers` |
| start | `POST /v1/sessions/{s}/processes`, keyed by the client, a `terminal` optional | `exec` |
| start a server | `POST /v1/sessions/{s}/servers/{n}/start`, keyed | `servers` |
| connect | `POST /v1/sessions/{s}/connect {port, key}`, then the process routes; info's `connect` says it is offered | `exec` |
| pipes, wait, signal, cancel, resize, close | `/v1/sessions/{s}/processes/{p}/…` | the scope it was started under |
| error kinds | every kind of [section 2](#error-kinds), and the wire's own (`unauthenticated`, `forbidden`, `limit`, `no_session`, `no_process`, `media_type`) | |

`exec` and `servers` imply neither the other; `servers` needs no
`read`. A principal holding `servers` alone is a server provider and no
starter, reads no file, runs no command and is told no environment. A
principal without `read` is not told the root: the info route gives
its last element alone, for a client older than draft 0.3, and a
client MUST take a root that is not absolute as withheld.

The server says its bounds in the info route, and the client sends no
more. Exec without a stream gives back at most the output bound of each
stream; past it the command has run and Exec is refused as `limit`.

### tunnel

tunnel is remote's wire, unchanged, over a WebSocket the workspace's
host dials out, for a workspace behind NAT or a firewall. It is not a
separate contract: what remote does not carry, the tunnel does not,
and its routes, scopes, sessions, bounds, error kinds and browser
checks hold inside it as over HTTP. Its own rules (enrollment, the
hub's proof, reconnecting within the lease, liveness and stream
bounds) are in its package doc.

## 15. Security considerations

- **No authentication in the library.** remote and tunnel put every
  request to the program's authenticator, which names a principal and
  its scopes; without one, every request is refused. A binding MUST
  NOT carry a credential in a URL, an error or a descriptor.
- **Scopes are capabilities.** `exec` is never implied by another
  scope, and it is what grants connecting to a port in the workspace
  ([section 9](#9-ports)); a forwarder binds the loopback alone. Running commands exposes a running server's environment, and
  writing defeats any output filter, so secret holders are offered
  under `servers` alone.
- **No browser clients.** A remote handler refuses a request carrying
  an `Origin`, a `Sec-Fetch-Site` other than `same-origin` or `none`,
  or a body of another media type than its route's. One made without
  authentication for a loopback listener answers a loopback `Host`
  alone, so a rebound name is refused.
- **Refusals cross by an allow-list.** A binding over a wire MUST send
  a refusal as its kind and fixed words, never the served error's own
  text: a refusal of a kind is that kind's words, or the system's fixed
  words for the error number it holds (`ENOSPC`, but for *outside*,
  whose words stand); a cancellation is the context's words; and a
  refusal of no kind is one generic message ("the workspace refused the
  operation"). The served text may name a path of the serving side's
  machine (a home directory, a mount's layout) in any form (after a
  newline, as `key=/path`, as a `file://` URL, with spaces in it), so
  no filter over it is trusted; draft 0.3's first text cut paths out
  of it, and leaked. A binding MAY add what it builds from the request
  itself: the name asked for, relative to the root, a signal's name, a
  port; and a refusal of the wire's own (a malformed request, a bound)
  is the server's words, made of the request alone. The serving side
  applies it, so a client cannot opt out; a server MAY send the served
  text as it is behind an option the program names for debugging, off
  by default (mcpworkspace's `WithErrorText`). The reference binding's
  is `internal/wireerr.Message`, which both wires use;
  `workspacetest.Run`'s `RefusalsNameNoServedPath` and `RunExec` check
  it over every wire's client, and the wire corpus holds a refusal of
  each kind and of none (#39).
- **The root over remote** is told in full only to a principal that
  may read.
- **Process ids** are random, and a process is reached only through
  the session that started it, by the principal that opened that
  session.
- **Names confine; processes do not.** See
  [isolation statement](#13-isolation-statement).

## 16. Conformance

**A conforming workspace** refuses every name as
[section 2](#2-names-and-confinement) says, reads and changes nothing
outside its root, blocks on no FIFO or device, gives a copy of the
environment it was constructed with, runs Exec as
[section 6](#6-exec) says, and describes itself as
[section 12](#12-descriptor) says.

**A conforming starter** is a conforming workspace that starts and
ends processes as [sections 7](#7-processes) and
[8](#8-ending-a-process) say.

**A conforming server provider** lists, starts and refuses servers as
[section 11](#11-servers-offered) says, and keeps an offering's secrets
out of what reaches the client.

**A conforming binding** maps each row of its table, refuses what it
does not carry as *unsupported* or by not offering it, and adds
nothing the contract cannot express.

The reference suite is Go package `workspacetest`:

| Table | Holds |
| --- | --- |
| `Run` | a workspace: every way out refused, what stays in works, nothing blocks on a FIFO, the environment a copy, Exec (argv resolution, the environment, a timeout, an interrupt, a descendant that left the group, the kinds of a program not found, a dir that is a file and output cut short, what it left running ended at the workspace's close), invalid names, the descriptor's members for its kind and an absolute root, concurrent use, refusals that name no served path over a wire (`Backend.Wire`), connect where offered |
| `RunStarter` | a starter: the pipes, the directory and environment (argv resolution, the environment as given), the lifetimes (context, timeout, close, exit, the workspace's close, a descendant that left the group), the required signals and the refusal of others, a terminal, refusals, concurrency |
| `RunExec` | the Exec table alone, over an `Execer`: a wire's client that carries Exec without a whole workspace (mcpworkspace's) |
| `RunServerProvider` | a server provider: the list and its secrets mark, the pipes, the directory, *no-server*, the lifetimes, standard error, secrets kept out of the output |
| `Confined` | the layout `Run` uses: a workspace beside a directory holding a secret, with links that lead out and one that stays in |

A backend runs the tables from its own tests, as `Local`, remote, the
tunnel and mcpworkspace do. A case that needs a descendant to leave
its group is skipped for a backend whose reach is `group`, and where
`setsid` is not on the `PATH`. The tables make real files, links, FIFOs
and processes, expect a POSIX shell and the common utilities (`sh`,
`cat`, `sleep`, `pwd`) on the workspace's `PATH`, and bound every wait,
so a process that was not ended fails rather than hangs.

**A server in another language** is checked through a Go client of
its wire. A server that speaks remote's `/v1` is dialled with
`remote.Dial` and run under `Run`, `RunStarter` and
`RunServerProvider`, which is how the remote and tunnel bindings are
themselves checked. A server that speaks mcpworkspace's methods is
reached with the mcpworkspace client: `RunServerProvider` and
`RunExec` run over it, while its other process methods and its files
are checked by mcpworkspace's own tests, since its client is not a
workspace.

**The wire corpus.** A server or a client in any language can check
itself without Go against the corpus of each wire: request and reply
exchanges, in order, over a served workspace laid out as the file's
`doc` says, covering the operations of each wire (but remote's stderr
route, a successful resize and a lease's lapse) and every error kind
(#42). `testdata/wire/remote.json` holds remote's (method, path, token,
body; status and reply), and `mcpworkspace/testdata/wire/mcpworkspace.json`
mcpworkspace's (JSON-RPC method and params after an MCP
initialization; result or error). A server replays the requests and
compares its replies, with what differs between servers or runs
(`${root}`, `${host}`, `${PATH}`, `${session}`, `*`) as placeholders; a
client maps each reply's refusal to its kind. The reference server and
client replay it in `remote/corpus_test.go` and
`mcpworkspace/corpus_test.go`, so it stays true; `-update` records the
replies of a changed server for review.

Open: #30 will hold a container backend to `Run` and `RunStarter`, to
[section 12](#12-descriptor)'s members, and to ending its instance at
close.

## 17. Versioning

This document is versioned with the Go module. A draft number changes
when a rule is added or changed; each draft records its changes in a
"Changes since" section. The module is pre-1.0, so a minor version may
change its API; a change that makes a conforming backend
non-conforming is listed in the changelog as breaking. A wire's version
is its path or prefix (`/v1`, `agentworkspace/process.`); a change a
conforming client of the old wire cannot read takes a new one.

## 18. Prior art

- **OpenHands workspace.** A workspace as a small value with a file
  system, one-shot execution and a descriptor, local or remote; the
  study in `../examples/openhands-workspace` this interface came from.
- **The Agent Client Protocol** gives the client file system and
  terminal methods an agent calls, and a session's additional
  directories; the terminal and roots notes above follow it.
- **E2B and Daytona** sandboxes expose files, commands and processes
  over an API to a runtime elsewhere, the placement remote binds.
- **The MCP stdio transport** shuts a server down by closing its input,
  waiting, then terminating and killing it, which Close follows.
- **agentsession RFC 0001** is the record a descriptor lands in, and
  defines the substitution rule that compares it.

## 19. Open questions

The issues that will add or change a rule here:

- #30: a container backend: conformance, descriptor, its instance
  ended at close.
- #34: named roots ([section 10](#10-roots)).

Draft 0.2 listed four places where the code and its doc comments
disagreed (the root, error kinds and messages over mcpworkspace, the
signals), and two questions with no issue (reach over a wire, a wire
corpus); draft 0.3 settles each, as its changes below say.

## Changes since draft 0.4

- [Section 13](#13-isolation-statement): the place statement, the
  answer to #9 (an offered server's isolation, widened to the whole
  place). It defines the members, each with its source (made, observed
  or declared), the rule that only a made statement from the party that
  built the place may relax policy, and that a reader ignores a member
  it does not know. Its JSON is [the example](#example) above. #9 is no
  longer open.
- [Section 13](#13-isolation-statement): the MUST covers statements
  about the place; a tool fact the person chose to trust is a separate
  rule.

## Changes since draft 0.3

- [Section 5](#5-commands): a program not found, by Exec or by Start,
  is refused with kind *not-exist* on every binding, naming the program
  as given (#46). `Local`'s refusal is `fs.ErrNotExist` and still
  `exec.ErrNotFound`; it crossed both wires as *other*.
- [Section 5](#5-commands): a `dir` that exists but is not a directory
  is refused with kind *invalid*, before anything runs, on every
  workspace (#48). `Local`'s refusal had no kind and crossed both wires
  as *other*.
- [Section 2](#error-kinds) and [section 6](#6-exec): the kind
  *cut-short* (#49). An Exec whose command exited while something it
  left running held its output open returns the output so far and its
  status with an error of that kind, which both wires carry (remote's
  `cut_short`, beside the output in the exec reply's last frame;
  mcpworkspace's `cutshort`). Go's `ErrCutShort` is `exec.ErrWaitDelay`
  too. `Local` returned `exec.ErrWaitDelay` with no output, and that
  only for status 0; it crossed both wires as *other*.
- [Section 6](#6-exec) and [section 8](#8-ending-a-process): what an
  Exec's command left running when it exited ends at the workspace's
  close at the latest, by the ladder and as far as the reach goes; a
  backend may end it sooner (#45). `Local`'s close ended only Start's
  processes, so an Exec's `cmd &` outlived the workspace. A group
  remembered past its leader's exit is signalled by its ID only while a
  remembered member holds it; a backend with no process table signals
  nothing, and that is stated as its gap. *cut-short* comes beside a
  result, not as a refusal ([section 2](#error-kinds)).
  `workspacetest`'s `Backend` and `ExecBackend` gain `CloseServed`, to
  close the workspace a wire's client is served by.
- [Section 6](#6-exec): the rule that an Exec's leftovers end at the
  close holds where the backend can still tell the command's group once
  the command has exited; one that cannot (no process table, reach
  *group*) signals nothing and states the gap, and `workspacetest`
  skips the case for a backend whose reach is *group* when the leftover
  outlives the close. `Local` reads the process table once per look
  for every group it keeps, forgets a remembered process two reads in
  a row miss, and lets a group go after two looks in a row find
  nothing of it running.

## Changes since draft 0.2

- [Section 6](#6-exec): a wire's cancel (#5, the wire half). A client
  names its command, cancels it by that name and reads the output so
  far; remote's exec takes a key, answers its header once the key is
  taken, and has a cancel route, and its output frame carries
  *interrupted*. mcpworkspace gains `process.cancel`, which ends a
  process as its context's end does and leaves it to read, and its
  client sends it when a start's context ends, rather than a close.
- [Section 6](#6-exec): Exec composed over a process carrier gives
  what a native Exec gives (#33); mcpworkspace's client has one
  (`mcpworkspace.Exec`), and `workspacetest.RunExec` runs the Exec table
  over an `Execer`.
- [Section 8](#8-ending-a-process): a wire tells its client the
  serving side's reach, and the client states it: remote's info route
  carries `reach`, and mcpworkspace gains `process.info`.
- [Section 7](#7-processes): a required set of signals (`INT`, `TERM`,
  `KILL`, `HUP`) every starter carries, the named set of thirteen a
  binding should, and a signal not carried refused as *unsupported*
  (#40). mcpworkspace carries the thirteen, where it carried three.
- [Section 1](#1-terminology): the root is absolute whenever it is
  known, and otherwise the withheld value, never a partial path (#36);
  a remote client takes the last element its info route gives a
  principal without `read` as withheld.
- [Section 11](#11-servers-offered): the `secrets` mark on a listed
  server, and that its absence proves nothing (#23).
- [Section 7](#7-processes): terminal mode (#29): a start with a
  pseudo-terminal of a given size, standard error merged, a resize, and
  a refusal as *unsupported*, never pipes, where a backend cannot give
  one; both wires carry it.
- [Section 9](#9-ports): `connect(port)`, a stream with a half-close
  to a port on the workspace's loopback, carried natively by both wires
  as a process of the session and granted with `exec`; a forwarder
  binds the loopback alone; a relay through a started process is a
  fallback binding, not the contract (#31).
- [Section 16](#16-conformance): the wire corpus (#42), request and
  reply exchanges per wire, replayed by the reference server and
  client.
- [Section 2](#error-kinds): every wire carries every kind both ways
  (#38). mcpworkspace's files carry the nine, and its process and
  server methods carry them too, as JSON-RPC error `-32011` with a
  `{kind}` datum.
- [Section 15](#15-security-considerations): a refusal over any wire
  crosses by an allow-list, its kind's fixed words, the system's for an
  error number, or one generic message, never the served text (#39);
  mcpworkspace sends that text only under `WithErrorText`.

## Changes since draft 0.1

- [Section 5](#5-commands): argv resolution (#4). A bare `args[0]` is
  looked up in the `PATH` of the process's own environment, absolute
  entries alone; with no `PATH` it is not found.
- [Section 4](#4-environment): a process's environment (#41). The
  command's entries are over the workspace's name by name, and each
  name reaches the process once, with the last value given it.
- [Section 4](#4-environment): a workspace reports the environment it
  was given and removes nothing; keeping secrets out is the program's
  (#37). `Workspace.Env`'s doc comment no longer says the provider's key
  is already removed.
- [Section 6](#6-exec): an interrupted Exec (#5) ends what the command
  started and returns the output so far, with exit status −1 and
  *interrupted*, beside the context's error. A wire MUST carry it;
  remote's change is pending.
- [Section 8](#8-ending-a-process): one ladder for every way a process
  is ended (#5): INT, then TERM, then KILL, a grace apart, with Close
  closing input first. The reference binding sent TERM then KILL for a
  started process and KILL at once for Exec.
- [Section 8](#8-ending-a-process): everything a process started
  includes the descendants that left its group or session (#32), and a
  backend states its reach (`group`, `descendants`, `all`).
- [Section 12](#12-descriptor): the descriptor's host and instance
  members (#3), as agentsession 0.14 defines them, which kind sets
  which, and that a local host must tell the machines apart; ref holds
  neither.
