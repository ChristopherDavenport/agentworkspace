# agentworkspace

Where an agent's tools act: a file tree, processes, a working directory
and an environment, behind one interface, so the same read, write, edit
and bash tools run unchanged against a directory on this machine, a
container or a remote runtime. The module imports the standard library
alone, its package `remote` included, which serves a whole workspace
over HTTP; `mcpworkspace`, a module of its own beside it, carries a
workspace's processes and files over an MCP connection, and `tunnel`,
another, serves a workspace behind NAT through a connection its host
dials out, and `compose`, a third, reads a docker compose file into the
services a maker runs beside a place.

```go
ws, err := agentworkspace.NewLocal(dir, env) // env: this process's, credentials removed
if err != nil {
	return err
}
defer ws.Close()

data, err := agentworkspace.Read(ws, "go.mod", 1<<20)
err = ws.WriteFile(ctx, "notes/todo.md", []byte("- ship it\n"), 0o644)
out, err := ws.Exec(ctx, agentworkspace.Command{
	Args:    []string{"go", "test", "./..."},
	Timeout: 2 * time.Minute,
})
```

Names are `fs.ValidPath` names relative to `Root`. A name that leaves
the workspace, absolute, climbing out with `..` or through a symbolic
link, is an error that `errors.Is` `ErrOutside`, for reads, writes,
removes and a command's `Dir` alike. Opening never blocks: a FIFO or a
device where a file should be opens, or fails, at once, and `WriteFile`
refuses one. An FS that can tell a link from its target implements
`fs.ReadLinkFS`, so a policy can follow a link inside the workspace
before it decides what a read of it really reads. `Env` is what the
constructor was given, a copy; nil is an empty environment, never the
host's. `Descriptor` (`Kind`, `Ref`, `Host`, `Instance`, `Root`) is
what a session records about where its tools ran, as agentsession's env
entry keeps it; `Local`'s names this machine's host, as the system does
or as `WithHost` says.

`Local` is a directory on this machine. Every file operation goes
through an `os.Root`, so a link that leads out is refused rather than
followed. The exception is `WithFollowLinks(dirs...)`: absolute
directories, resolved and opened as roots of their own at `NewLocal`,
that a link inside the workspace may lead into and be followed, as
though what it leads to were in the workspace, for reads, listings,
stats, writes, removes and a command's `Dir`. Inside a followed
directory a link or a `..` is followed only back into the workspace or
into another followed directory; anywhere else is `ErrOutside` still,
and every act goes through one of the roots, never the plain path.
`Local.FollowLinks` reports the directories, for a policy that reasons
about where a link leads. The option is `Local`'s alone; `remote`,
`tunnel` and `mcpworkspace` carry whatever the workspace they serve
does.

Read roots are directories outside the workspace a caller may read and
never write, such as a module cache. A workspace that offers them is a
`ReadRooted`: `ReadRoots()` names them, absolute, as the workspace's
own processes see them (a container's module cache is its own), and
`ReadRootFS(dir)` reads one with the workspace's `FS` rules (no
blocking open; `..`, an absolute name or a link out of that root,
the workspace included, is `ErrOutside`). `ReadRootsOf(ws)` asks any
workspace. `Local` offers the dirs `WithReadRoots(dirs...)` names,
each opened as an `os.Root` at `NewLocal`, which refuses one that is
relative, missing or not a directory, `/`, `$HOME` or above it, the
workspace, above it or inside it, a `WithFollowLinks` dir or one
overlapping it, or a path with a `.ssh`, `.aws` or `.gnupg` element. A
read root is not part of the workspace: `FS`, `WriteFile`, `Remove`
and a command's `Dir` treat a name that reaches one, through a link
or not, as any other way out. Whether a model may read a root is the
product's policy. `workspacetest.RunReadRoots` holds the tables a
backend that offers roots keeps; only `Local` offers them so far.

`Local`'s processes are not confined: a shell reaches whatever the
user can, and the product's policy is what stands in front of it.
`Exec` runs each command in a process group of its own, so a timeout
or a cancel ends what it started too; a cancel still returns the output
so far, marked `Interrupted`, beside the context's error. `Local` runs
on Linux and macOS. On Linux an end also reaches the descendants that
left the group (`setsid`, a shell's jobs), found through `/proc`; on
macOS it reaches the group alone. `ReachOf` says which.

[RFC 0001](docs/rfcs/0001-workspace-contract.md) specifies the contract
every backend keeps, for an implementation in any language: names and
confinement, files, the environment, commands, Exec, processes and how
they end, offered servers and the descriptor, with this module as its
Go binding, `remote` and `mcpworkspace` as its wires, and
`workspacetest` as its conformance suite.

## Long-lived processes

A workspace that can run a process for longer than one call is a
`Starter`. `Start` returns a `Process` with pipes to its standard input
and output, `Wait`, `Signal` and `Close`; its standard error goes to
`Command.Stream`. Its first use is an MCP stdio server running in the
workspace rather than beside the agent:

```go
p, err := agentworkspace.Start(ctx, ws, agentworkspace.Command{
	Args:   []string{"my-mcp-server", "--stdio"},
	Stream: serverLog, // its standard error
})
if err != nil {
	return err // errors.ErrUnsupported when ws cannot start processes
}
defer p.Close()
transport := &mcp.IOTransport{Reader: p.Stdout(), Writer: p.Stdin()}
```

A process lives no longer than its owner. `Close` closes its input and
gives it a moment to leave, as the MCP stdio shutdown asks, then sends
SIGINT, SIGTERM and SIGKILL, a moment apart; the context's end,
`Command.Timeout` and the workspace's `Close` end it too, with the same
signals, as an interrupted `Exec` does; each ends everything it
started, and when it exits by itself what it left running goes with it. `Starter` is
an interface of its own, beside `Workspace` as `fs.ReadLinkFS` is beside
`fs.FS`, so a workspace that only stores files, or a runtime that runs
one command at a time, is still a `Workspace`.

A command started with `Command.Terminal` runs on a pseudo-terminal of
that size, its standard error merged into its output, and
`agentworkspace.Resize` changes the size; a backend that cannot give
one refuses the start with `errors.ErrUnsupported` rather than run it
on pipes. A workspace that is a `Connector` opens a byte stream to a
TCP port on its loopback (`agentworkspace.Connect`), and `Forward`
exposes one on this machine's loopback alone:

```go
ln, err := agentworkspace.Forward(ctx, ws, 8080) // a dev server in the workspace
// ln.Addr() is 127.0.0.1:<port>; each connection to it is a stream to 8080 there.
```

## Servers a workspace offers

A workspace may hold MCP servers of its own, such as one installed in a
container's image or one a host runs beside a sandbox: such a workspace
is a `ServerProvider`. `Servers` lists them (a `Server` is a name, as
`ValidServerName` holds it, and a description), and `StartServer` starts
one by name as a `Process` whose pipes carry the MCP stream, with
`Start`'s lifetime. A name it does not offer is `ErrNoServer`. Which
servers a session connects to stays the program's choice. `Offer` makes
one from a `Starter` and a command per server, for a workspace whose
servers are programs installed in it:

```go
ws, err := agentworkspace.Offer(local, []agentworkspace.OfferedServer{
	{Server: agentworkspace.Server{Name: "rag", Description: "the project's index"},
		Command: agentworkspace.Command{Args: []string{"rag-mcp", "--stdio"}}},
})
```

A server given a credential names it in `Secrets`, each a variable its
`Command.Env` sets once, and `WithOutputFilter` has the `Offering` read
that server's standard output and standard error through a filter told
the values, so a server that quotes its own token (an env tool, an
error message) does not hand it to the session. The root imports no
redactor; agentredact's standard-library-only `secrets` module is the
filter it is shaped for:

```go
ws, err := agentworkspace.Offer(local, []agentworkspace.OfferedServer{
	{Server: agentworkspace.Server{Name: "github"},
		Command: agentworkspace.Command{Args: []string{"github-mcp", "stdio"}, Env: []string{"GITHUB_TOKEN=" + tok}},
		Secrets: []string{"GITHUB_TOKEN"}},
}, agentworkspace.WithOutputFilter(func(_ string, values map[string]string, r io.Reader) io.Reader {
	return secrets.New(values).Reader(r, nil) // github.com/ChristopherDavenport/agentredact/secrets
}))
```

`Offer` fails closed: a server that names secrets is refused without a
filter, and so is a secret whose value is empty. The filter is told its
own copy of the values, once for each stream, and the two are read at
once; a filter that gives no reader, or panics, fails the start, and one
that holds standard error back is given a short grace when the server
ends. Standard error is never forwarded in part: when it cannot be
filtered whole and in order (the filter more than a megabyte behind,
so the lag can reach about twice that; the grace past; the filter
failing) it is cut for the rest of the server's life, after one line of
this package's own, `agentworkspace: <server>: standard error cut
(<reason>)`, and nothing of the server's follows. Standard output is
not cut. A secret holding a newline (a PEM key) is not found on its raw
spelling by a filter that works a line at a time, as agentredact's
`secrets` does.

It is a backstop: a value the server encodes otherwise (base64, split
across messages) passes through, and a very short value ("1", "true")
is replaced inside the server's JSON-RPC too, which breaks the
conversation rather than leak. It covers the offered servers' own
output and nothing else: an `Offering` embeds its `Starter`, so its
`Start` and `Exec` run anything unfiltered, as the same user, and a
client of a workspace that runs its commands (one served through
`mcpworkspace.NewProcesses` answers `process.start` as well as
`servers.start`, and `remote` with `exec` runs `Exec` and `Start`) can
read a running server's environment from `/proc/<pid>/environ`, and a
client that may write the workspace can change a server's code, config
or `PATH` there and have it print its secret in an encoding no filter
looks for. A secret-holding server is offered safely only from a
workspace the client can neither run commands in nor write, as dax's
box host does, each server a unit in its own container, or through
`remote` (or `tunnel`) to a principal holding the `servers` scope
alone: `exec` exposes the environment through `/proc`, `write` defeats
any filter.

## Over MCP: mcpworkspace

`github.com/ChristopherDavenport/agentworkspace/mcpworkspace` is for a
program whose tools act in a workspace at the other end of an MCP
connection it already has, such as a sandbox's: the server half answers
for a `Workspace`, and the client half is that workspace's `Starter` and
read-only file system on this side. It rides the program's connection
rather than dialing one, so a program that relays one stream (stdio
through a container's exec) carries the workspace on it too.

```go
// In the sandbox, on each session's server:
mcpworkspace.ServeFiles(srv, ws.FS())
procs := mcpworkspace.NewProcesses(ws) // ws is a Starter
err := procs.Register(srv)

// On this side, before the client connects:
err = mcpworkspace.RegisterClient(client)
// ... then, once it has, with a context that ends with the connection:
done, end := context.WithCancel(context.Background())
c := mcpworkspace.Conn{Session: cs, Bounds: wire.DefaultBounds(), Done: done}
c.Reach, c.Bounds, err = mcpworkspace.ProcessInfo(ctx, cs) // what the server keeps
p, err := mcpworkspace.Start(ctx, c, cmd)
out, err := mcpworkspace.Exec(ctx, c, cmd) // Workspace.Exec's rules, over the process methods
fsys := mcpworkspace.NewFS(mcpworkspace.SessionSource(cs))

// And to hang up: end Done (or close every process) first, since the
// session's close waits for the requests in flight and a process's wait
// is one for as long as it runs. The server ends the processes when the
// session ends.
end()
cs.Close()
```

Two transports connect a program's MCP client to a stdio server in a
workspace, here or at the other end of the connection, each `Connect`
starting a new one, so a client that connects again after a server
ended gets a fresh server:

```go
// A server the program names a command for, started in the workspace:
t := mcpworkspace.CommandTransport(ws, agentworkspace.Command{Args: []string{"my-mcp-server"}})
// A server the workspace offers, by name; over a connection, the
// workspace there is mcpworkspace.Servers(conn):
t = mcpworkspace.ServerTransport(mcpworkspace.Servers(conn), "rag", serverLog)
```

A server the program reaches on its own, on this machine or at a URL,
needs neither: it is the SDK's command or streamable HTTP transport.
On the server half, `NewProcesses` answers `agentworkspace/servers.list`
and `servers.start` when its workspace is a `ServerProvider`; on the
client half, `ListServers` and `StartServer` call them, and a server
that does not answer them offers none.

The processes are custom JSON-RPC methods (`agentworkspace/process.*`),
never tools, so nothing offers them to a model; the files are one
read-only resource template, `agentworkspace:///{op}{?path}`. Package
`mcpworkspace/wire` names the protocol in the standard library alone,
for a program that only relays or answers the methods. What the
connection is, how it is authenticated and whether it is made again are
the program's.

## Over HTTP: remote

Package `remote` serves any workspace over HTTP and is one at the
other end: every file operation, write, `Exec` and started process
crosses the wire on its own, and the tools and their policy stay on the
client's side (the primitive cut; a sandbox that should run the tools
themselves is cut at the tool calls instead, as dax's executor is).

```go
// The server: a plain http.Handler; TLS, the listener and the
// authentication are the program's. authenticate is the program's own:
// it says who a request is from and what that principal may do.
h, err := remote.NewHandler(ws, remote.WithAuthenticator(func(r *http.Request) (remote.Principal, error) {
	name, err := authenticate(r) // the program's check of its credentials
	if err != nil {
		return remote.Principal{}, err
	}
	return remote.Principal{Name: name, Scopes: []remote.Scope{remote.ScopeRead, remote.ScopeWrite, remote.ScopeExec}}, nil
}), remote.WithChallenge("Bearer")) // a 401's WWW-Authenticate names the program's scheme
defer h.Close() // ends every session's processes
http.Handle("/", h)

// The client: a Workspace, a Starter when the server can start and
// the principal holds exec, and a ServerProvider when the server offers
// MCP servers and the principal holds servers. Its credentials are in
// the program's HTTP client (a Transport that sets the Authorization
// header, or a client certificate).
ws, err := remote.Dial(ctx, "https://host/", remote.WithHTTPClient(hc))
defer ws.Close()
```

The package ships no authentication: it asks the program's
`Authenticator` who each request is from and grants that principal's
scopes, and the client sends whatever the program's `http.Client` sends.
Every request is put to the authenticator, whatever its route; with no
authenticator every request is refused, unless the handler was made
`WithInsecureNoAuth`, and such a handler answers only a loopback Host. A
request that looks like a browser page's (an Origin, a cross-site
`Sec-Fetch-Site`, a body of another type than its route's) is refused in
every mode. `read` covers the files' reads, `write` writes and removes,
and `exec` runs anything: `Exec`, the processes and the environment,
which a client without it is not told. `exec` is never implied by `read`
or `write`. A served `ServerProvider`'s MCP servers take a scope of
their own, `servers`: the client lists them and starts one by name
(`Servers`, `StartServer`), each a process of its session, and runs no
command; `servers` and `exec` imply neither the other, `servers` needs
no `read` to dial (a client holding it alone reads no file: its
`FS`, `WriteFile` and `Remove` are `ErrForbidden`), and a process's
routes take the scope it was started under. A session is its
principal's, so its close ends every process in it, whichever scope
started it. The server starts it, so an
`Offering`'s `OutputFilter` reads its output before a byte is sent, and
its secrets never cross the wire. `Dial`'s client is a `Starter` exactly
when the server can start and the principal holds `exec`, and a
`ServerProvider` exactly when the server offers servers and the
principal holds `servers` (`*Client`, `*StarterClient`, `*ServerClient`,
`*StarterServerClient`). A client's processes live in a session it
opens at its first `Start` or `StartServer` and renews on a lease
(`DefaultLease`); when the lease lapses,
or the client closes, the server ends every process the session started,
and a process is reached only through its own session, by the principal
that opened it. `Exec` streams its output as NDJSON frames, and its
process ends with the request. Errors keep their sentinels across the
wire (`ErrOutside`, `fs.ErrNotExist` and the rest), and every bound
(body sizes, sessions, processes per session, a listing) is an exported
constant or option. The routes are in the package doc.

## Behind NAT: tunnel

`github.com/ChristopherDavenport/agentworkspace/tunnel` is for a
workspace the server cannot dial. Its host dials out over a WebSocket,
and serves the workspace to the server through it, on remote's wire
unchanged: the host is the HTTP/2 server inside the tunnel (h2c on the
WebSocket's bytes), the server the client.

```go
// The workspace's host: dial the hub and serve ws until ctx ends,
// dialling again after a drop. The scopes are this end's to grant; the
// credentials are the application's, in its HTTP client or a header.
err := tunnel.Serve(ctx, "wss://hub.example/tunnel", ws,
	tunnel.WithScopes(remote.ScopeRead, remote.ScopeWrite, remote.ScopeExec),
	tunnel.WithHeader(func(ctx context.Context) (http.Header, error) {
		return http.Header{"Authorization": {"Bearer " + credential()}}, nil
	}))

// The server: a Hub mounted where the hosts dial. The enrollment is the
// application's authentication: it names the workspace an upgrade is
// from, or refuses it, before the upgrade is answered.
hub, err := tunnel.NewHub(tunnel.WithEnrollment(func(r *http.Request) (string, error) {
	return enrolled(r) // "build-1", or an error
}), tunnel.WithChallenge("Bearer"))
defer hub.Close()
http.Handle("/tunnel", hub)

ws, err := hub.Workspace(ctx, "build-1") // waits for it to connect, bounded by ctx
defer ws.Close()
```

Over `wss://`, TLS proves the hub to the host, and a bearer credential
in the upgrade, as above, is safe. Over a `ws://` loopback URL, as
behind an `ssh -R` forward, whoever binds the port first gets the
upgrade and everything in it, so there the upgrade carries no bearer
token or other reusable credential, only what is good for one dial,
and the application proves the hub itself: the `Hub` adds its headers
to the 101 (`WithProofHeader`), and `Serve` checks them
(`WithHubProof`) before it serves anything. The package doc, and its
`HubProof` example, show such a proof: an HMAC under a key both ends
hold, never sent, over a nonce the hub issues before each upgrade
(statelessly, MACed under a secret of its own) and takes once within a
short lifetime, both MACs binding the workspace's name and the run's
instance id. It holds against an impostor that cannot reach the hub
(the `ssh -R` case, with `ExitOnForwardFailure`): an upgrade it
captured is over a nonce no hub issued. It binds no connection, so one
that can reach the hub relays to it, and where the hub is reachable,
use `wss://`. One that fetched real nonces before taking the port gets
a replay within their lifetime for each upgrade it collects, so the
workspace end stops, rather than dial again, at a hub that fails the
proof (ending `Serve` from the hook, which otherwise tries again
within the lease after a connection that served) and after a few
upgrades in a row left unanswered.

One `remote.Handler` serves every connection, so a session and its
processes outlive a drop shorter than the lease, and the server's
client renews through the next connection; what was in flight, a
process's open pipes included, fails and is not sent again. A drop past
the lease ends the processes, as over HTTP. A second connection for a
connected name replaces the first. HTTP/2 pings notice a dead tunnel at
both ends; a WebSocket message, the workspaces a hub holds and the
streams a tunnel carries are bounded. A workspace's offered MCP servers
cross as they do over HTTP: `WithScopes(remote.ScopeServers)` grants
the server the servers alone, no file and no command, its `Workspace`
a `ServerProvider` and no `Starter`. The package doc has the
details.

## Fetching into a place with no network: fetch and ecosystem

Two packages in the root module serve any place, a `Workspace` or a
container, and know no kind of place. They need no tag beyond the root's.

- `fetch` brings outside files to a place that has no network. A
  `fetch.Request` names argv commands (no shell), their variables, the
  hosts they may reach, the project files they start from, the caches
  they fill and what comes back. `fetch.Prepare` copies the start files
  out of an `*os.Root`, leaving out what a snapshot of the project would,
  refuses links, FIFOs, oversized files and refused content, and diffs
  each against HEAD. A `fetch.Runner` runs the commands in a
  place that reaches only those hosts. `fetch.Fetch` brings the changed
  files back into the project through an `os.Root`, all or nothing.
- `ecosystem` says what a language needs in such a place: its
  toolchain, its caches (shared read-only, or kept to the place), the
  variables that keep it offline, its dependencies as a `fetch` request,
  the commands that run after a fetch, and notes for the model. The
  shipped languages (Go, npm, pnpm, cargo, uv) are JSON config
  (`ecosystems.json`), and `FromConfig` builds one from any config.
  Credentials go to the fetch side only, and nothing a fetch runs
  executes package code. A language's `refuse` names files and strings
  that stop a fetch with a clear message; it is a courtesy, and the flags
  of the fetch's commands are the defence.

`ecosystemtest` is the conformance table every ecosystem holds to, in a
place with no network: a warm cache builds, a cold one fails fast, a
fetch and its after-fetch step build, and nothing writes a shared cache.
It takes the place and the fetch runner as parameters; the fakes in it
run offline.

## Containers: container

`github.com/ChristopherDavenport/agentworkspace/container` describes a
container as a place over the docker CLI, in the root module and the
standard library alone. A `container.Config` names the image, the runtime
(`runsc`, `kata` or `runc`, or docker's name for it when that name is of the
same runtime), the user (uid:gid in decimal), the bind mounts and named
volumes, the tmpfs paths with their size and mode, the environment
(`NAME=value` entries, added to the image's own ENV), the limits, the labels and the network (mode `none`,
or `allow` with a proxy sidecar, below). `RunArgs`, `OneShotArgs` and `ExecArgv` return the
docker command lines, and an error: `RunArgs` makes a detached container kept
up, `ExecArgv` a command run in it, and `OneShotArgs` a command run in a fresh
one that is removed after. `RunArgs` and `OneShotArgs` validate the
configuration first, and `OneShotArgs` and `ExecArgv` refuse an empty argv.
`Place` returns the made part of the place statement the container is.

`Validate` refuses a configuration this package will not make. It refuses a
name or volume name of one character, a runtime name of another runtime's
family, a user whose uid or gid is 0, a network mode other than `none` or
`allow`, and an `allow` with no hosts or no proxy, or a host that is not a
valid entry (see `ProxyRules`). It refuses an environment entry that is not
`NAME=value` with a valid name: an entry with no `=` would make docker copy
the host's variable of that name into the container. Under `allow` it also
refuses an entry that sets a proxy variable, which the package sets itself. It
refuses a path with a `:`, a `,` or a double quote in it, where docker reads
those as separators. It refuses two mounts or
tmpfs paths at one target. A bind source must be an absolute path that
exists, given as its resolved path: one that is a link, or goes through one,
is refused, since a box could swap a directory in its project for a link to
`~/.config` and a later mount of that path would follow it. The resolved path
is both what is checked and what is mounted. It is refused when it is the
root, the user's home directory or a directory holding it (every bind is
refused when the home directory cannot be found), `/run`, `/var/run`, `/proc`,
`/sys`, `/dev` or a path under one of them (a tree that is itself a link is
also checked by what it resolves to), or when it is or holds a docker socket:
the usual ones, the one `DOCKER_HOST` names and the one under
`XDG_RUNTIME_DIR`. A directory under the home directory, such as a project,
may be bound.
`ExecArgv` checks its name and user the same way.

What the arguments set, for every container:

- The user is the configured uid:gid, and the processes start in the work
  directory.
- No capabilities (`--cap-drop ALL`) and `no-new-privileges`.
- A read-only root, with each tmpfs writable: its path with exec allowed and
  its mode, which is 1777 unless a mode is given, and its size when one is
  set.
- A bind mount is `--mount type=bind`, so a source that is missing fails
  rather than being created as root; a read-only mount adds `readonly`. A
  volume is `type=volume` with `volume-nocopy`, so the image's files are not
  copied into it.
- The environment is the image's own ENV, which docker applies, with the
  configuration's entries added to it or overriding its names, and nothing
  else from the host.
- Memory with no swap beyond it, CPUs (both under runc and runsc) and a
  pid limit. A runtime that gives
  the container processes its own kernel (runsc and kata) also gets a
  `nproc` ulimit, since the pid limit counts this machine's processes, not
  the sandbox's.
- Under `kata`, the VM's `default_vcpus` annotation (the CPUs rounded up, at
  least one) and `default_memory` (the memory limit in MiB, at least one),
  in place of `--cpus` and `--memory`: with those, Kata resizes the VM by
  hotplug, which fails under nested virtualization such as WSL2.
- `--log-driver none`: docker keeps no log of the container's output.
- `--network none`: the container has no route out. Under `allow`, it is
  `--network <name>-net`, an internal network with an isolated gateway, and
  the proxy variables below are set.

These are the docker arguments this package passes, and the docker tests check
that they run under runc, runsc and kata. The package makes no claim beyond them.

The lifecycle runs docker through the `Docker` seam; its default is `CLI`,
the docker command on PATH. The seam's `Run` writes the command's output to
the writers it is given and returns its exit code, which is not an error; it
returns an error only when docker could not run or the context ended.

Every container ends with its maker: there are no kept containers. `New`
takes the container's lock (a file in `DefaultLockDir()`, which is
`os.UserCacheDir()/agentworkspace/containers`, or `WithLockDir`) and makes
the container; a container of its name already there, made by this package
or not, is refused, and so is a second `New` of a held name, with
`ErrLocked`. The name prefix `agentworkspace-run-` is reserved for one-shot
runs, which `New` refuses, and so is `agentworkspace-fetch-`, which
`FetchRunner` names its containers with. A container that does not start is removed again.
A run that failed to start removes only a container this owner made under the
name, by its id, so another owner's container of the name is never removed.
`New` and `Run` read the docker endpoint once, with `docker context inspect`;
a remote endpoint (anything but `unix://` or `npipe://`) refuses a
configuration with a bind mount, since a bind's source is checked on this
machine and a remote docker would mount its own paths. Volumes are fine there.
Each container carries `OwnerLabel`, the owner of its lock directory: a random
ID the directory keeps in its `owner` file, made the first time, so a renamed
machine keeps its containers and one owner's calls never touch another's. Two
hosts that share a lock directory are one owner. `Exec` runs a command in it
and returns its exit code,
which is not an error; cancelling its context ends the docker client only,
and the command runs on until `Close`. `Close` ends the container with
`docker rm -f -v`, by its id, and releases the lock. `Descriptor` is what a
session records: kind `container`, ref the content id of the image the
container runs, instance its id, root its work directory, and host the name
of the docker endpoint's host when that endpoint is a remote one.

`Run` runs a command once in a fresh container, holding a lock of its own for
the run. A run that ends with exit 0 removes its lock file. Any other end (a
non-zero exit, a docker run that failed, or a cancelled context) waits for
docker to return and removes the container by its name, with `docker rm -f
-v` on a context of its own; the lock file goes once that removal succeeds. A
run whose program crashed leaves its lock file and perhaps its container,
which `Sweep` finds.

`List` reports the containers this package made, with their owner and whether
their lock is held now; a container gone while it lists is left out.
`Remove` takes a container's lock and removes it, refusing one whose lock is
held (`ErrLocked`) or that another owner made. `Sweep` takes labels, which it
refuses empty, and a `recover` function: it considers only containers carrying
those labels, of this owner, with a lock file here whose lock it can take, and
whose name still holds the listed container once the lock is taken. It removes
each only after `recover` returned nil for it under the lock, so the work in a
crashed session's container is taken back before it goes; `recover` is not run
for a one-shot run's or a fetch's container, which is removed with its lock file.

`ImageEnv` reads an image's own environment, which docker applies to every
container made from the image and `Config.Env` adds to, and `ImageDigest` an
image's content id. Both need the image to be on the docker host already;
neither pulls it.

Output: `Exec` and `Run` return each of a command's standard output and
standard error bounded at `MaxOutput` (1 MiB). A stream longer than that keeps
its first bytes and ends with a line `[output cut at N bytes]`, where N is the
number of bytes kept. `ExecStream` and `RunStream` write the output to the
writers they are given as it comes, keeping none of it.

The docker tests run real containers under `go test -tags docker
./container/ -run Docker`, on each of runc, runsc and kata that docker
lists. `TestDockerAllow` builds the proxy program in `testdata/proxy` and
runs an allow box with its sidecar: from the box, `example.com` is reached
through the proxy when this machine reaches it, `example.org` is refused, and
a direct connection past the proxy fails; then `Close` and a one-shot `Run`
leave no container, network or lock file behind.

The package also holds the egress proxy a container's network `allow` goes
through, ported from dax's box proxy. A `ProxyRules` has `Allow`, host
names taken exactly, as `*.domain` (every name below `domain`, not `domain`
itself) or as `*` (any name), each but `*` optionally with `:port` (that host
on that port only; an entry with no port takes ports 80 and 443), and `Deny`, address prefixes the proxy never
dials on top of the addresses it always refuses (this machine, private and
link-local ones, CGNAT, NAT64, and any address with an IPv6 zone). A request's
host must be a host name or an address with no zone before the allow list is
asked, so a zone cannot end in an allowed suffix. `HostAddresses` lists this
machine's own addresses. `NewProxy` and `ServeProxy` serve the
proxy (CONNECT and absolute-URI plain HTTP, on the ports the entries take), and
`ReadProxyRules` and `WriteProxyRules` hold its rules file. A bad or missing
file refuses every request. `ProxyMain` is what a program's hidden subcommand
runs for the sidecar.

A network `allow` container reaches the hosts its `Network.Hosts` name, through
an egress proxy the package runs as a sidecar. `Config.Proxy` is a
`ProxySidecar`: `Binary`, an absolute path to a regular file of the caller's
program, which is mounted read-only into the sidecar; `Args`, the program's
arguments before the proxy's own flags (such as `box proxy` for a program
whose subcommand is that); `Image`, the sidecar's image, which is the
container's when empty; and `Deny`, address prefixes the proxy never dials.
The rules always deny `HostAddresses()` as well, so a name that resolves to
the docker host's own address does not reach it. The proxy listens on port 3128
and serves only the allow list. The program must lie outside anything any
container can write: a check sees only the configuration it is given, and a
box with network `none` that could overwrite the program would change what a
later sidecar runs.

`New` makes an allow container's parts in this order, under the container's
lock, and `Run` makes the same parts for its run. `New` first checks the name,
so a refused name makes no sidecar; then both clear the sidecar and network a
crashed `New` or `Run` left under the name, when this owner made them (one
another owner made, or no one labelled, is refused, naming it). Then they make
the shared network
`agentworkspace-egress`, if it is missing (a bridge whose containers cannot
reach each other, `enable_icc=false`, read back; one of this package's made
without it is made again when no container uses it; never removed),
the internal network `<name>-net`, which must report an isolated gateway, and
the rules file `egress.json` in `<lock dir>/<name>.proxy`. The sidecar
`<name>-proxy` runs on runc with the program and the rules mounted read-only;
it is joined to the shared network and then connected to `<name>-net`, and its
address there is read, and its proxy must answer its health check before the
container runs. The container runs on `<name>-net` with `HTTP_PROXY`,
`HTTPS_PROXY` and their lower-case forms set to the proxy's address, with
`NO_PROXY` and `no_proxy` set to `localhost,127.0.0.1` and `NODE_USE_ENV_PROXY`
set to `1`. The docker engine must be Docker 28 or newer, and a remote docker
is refused, since the sidecar's program and rules are bind mounts on this
machine. A writable bind that holds or lies inside the lock directory in use
or `DefaultLockDir()` (where it would be, when it is not made yet), or that
holds the sidecar's program, is refused, since a container could then rewrite
the proxy's rules or the program the next sidecar runs. The docker test checks
that a box reaches none of this machine's IPv4 addresses or its network's
gateway. Label keys under this package's prefix are reserved: `New` and `Run`
refuse a caller's, so no caller can mark a container as a sidecar.

`Close` removes the container, its sidecar, its network and its rules
directory; the shared egress network stays. `Remove` ends a name's container,
then the sidecar, network and rules its box left, under the same lock, and
clears them even when the container is already gone. `Sweep` clears them for
each box it removes, and also for a box with no container and a free lock whose
sidecar or network is left. A sidecar is found by its label, the box's name as
its value, never by its name, and `List` reports boxes only.

`NewStarter` makes an `agentworkspace.Starter` over a `Config`, and a
`Workspace`: `Start` and `Exec` each make a container of the configuration of
their own, named `agentworkspace-proc-` and random digits, and the container
ends with its process. So ending a process (its `Close`, its context, its
timeout or the starter's `Close`) ends everything it started, whatever group or
session it moved to, and the image needs no shell, though the conformance
tables run shell scripts in it. The consequence is that two processes share only
what is mounted: a file one writes outside a mount, or in a tmpfs, is not there
for the next, and neither sees the other's processes. The image is resolved to
its content id once, when the starter is made, and every container is made from
that id with no pull: an image that is not on the docker host is an error that
says to pull it. `Descriptor` is kind container, that id as its ref and the work
directory as its root; its instance, 16 random hex digits, names the starter
(every process's container is gone with its process, and what lasts is what is
mounted), so a new starter is a new instance. Its reach is `all`.

The starter's files are the host directory its work directory mounts, when the
work directory is exactly the target of a bind mount: `FS`, `WriteFile` and
`Remove` act on that directory on this machine, and a read-only mount refuses
writes with `fs.ErrPermission`. A mount or a tmpfs under such a work directory is
refused, since the files this side reads would differ from the ones the process
sees. When the work directory is a volume, a tmpfs or the image's own, the
starter has no files this side can read, and `FS`, `WriteFile` and `Remove` are
errors that are `errors.ErrUnsupported`. A command's `Dir` is checked in the
files when there are some, and without them only the root is known. The program
is looked up in the created container before anything runs, with `docker cp`,
on the `PATH` of the starter's `Env` with the command's over it, and a name
that is not found is `fs.ErrNotExist`: the image's own `PATH` is not used, so a
`Config.Env` that sets no `PATH` finds no bare name, and `ImageEnv` reads the
image's variables to put in `Env`. A program in a tmpfs is not seen by the
lookup. A terminal is `errors.ErrUnsupported`.

A secret goes in by name. `Config.SecretEnv` names variables whose values are
secret: an entry of `Env`, or of a command's env, with a listed name is given to
docker as `-e NAME` and its value is put in the environment of the one docker
process that makes the container (`EnvDocker`, which `CLI` is), so it is in no
command line that `ps` shows. It is still visible to `docker inspect`, to
anyone who can use the docker socket, and to the container's own processes. A
secret with a `Docker` that is not an `EnvDocker` is refused before anything is
made. `Sweep` removes what a program that crashed left, as it does a one-shot
run's, without a recover, since `New` refuses the prefix. `New` records the
names of `SecretEnv` (never a value) in a container label, `SecretEnvLabel`, set
empty when there are none so an image's own label is never read for it, and
`Attach` reads them back, so an attached container's `Exec` passes a listed name
as `-e NAME` with its value in docker's own environment, as one `New` made does;
a malformed label is an error from `Attach`. An `Exec` whose env has no entry of
a listed name passes nothing for it: the container's own environment holds what
`New` gave it. `agentworkspace.Offer`
over a starter runs each server in a container of its own, its secrets given by
name and the filter reading its output.

The starter's docker tests, `TestDockerStarterConformance` (`RunStarter` and `Run`),
`TestDockerStarterSecrets`, `TestDockerStarterOffer`,
`TestDockerStarterServerProvider`, `TestDockerStarterSweepsALeftover`,
`TestDockerStarterRefusesAReplacedBindSource` and
`TestDockerStarterAllow` (runc), run under `go test -tags docker ./container/
-run DockerStarter` on each of runc, runsc and kata that docker lists (on kata
`Run` takes a couple of minutes: a container takes about seven seconds there to
make, run and remove). A process's `Wait` is -1 when a signal the
starter sent ended it, and so is 137 once any signal was sent, since kata ends
a process asked to terminate with SIGKILL. They run
the image named by `AGENTWORKSPACE_STARTER_IMAGE`, `busybox:latest` when it is
unset, which must be on the docker host already and hold `sh`, `setsid` and the
common utilities the tables use (`cat`, `sleep`, `pwd`, `env`, `head`, `grep`,
`mv`, and `wget` or `curl` for the allow test).

`FetchRunner` is a `fetch.Runner` over a container: `Config` is its template
(image, runtime, user, limits, labels, tmpfs, environment and `Proxy`), and each
job makes a fresh container from it, named `agentworkspace-fetch-` and random
digits, mounts the job's input read-write at `/fetch/input` and its staging at
`/fetch/staging`, starts the commands in `/fetch/input` joined with the job's
directory, and removes the container when the job ends. A job with no hosts
runs with no network and no proxy; one with hosts runs on an allow network
through the template's `Proxy`, which is then required. The commands run with
no shell, as the template's user, in a container whose root is read-only; HOME
comes from the template's environment and should be a tmpfs path, and the
image's own environment applies as docker applies it, with the template's
over it. The input and staging directories are resolved through their links
before they are mounted, and the job's directory must exist under the input,
checked before docker runs, so docker never makes it as root. The first
command that exits non-zero ends the job and is named in its result; the
result keeps the last `fetch.MaxOutput` bytes of both streams, so the error a
noisy tool prints last is kept. A clean job removes its lock file; a job whose
container could not be removed releases its lock and keeps the file, and
`Sweep` removes such a fetch as it does a one-shot run, without `recover`
(`New` refuses the `agentworkspace-run-` and `agentworkspace-fetch-`
prefixes). A template that sets mounts, a name, a work directory or a network
is refused.
`TestDockerFetchNoHosts` and `TestDockerFetchHosts` run it on runc.
`TestDockerEcosystem` runs the ecosystem conformance table on real containers
for the four shipped languages, go, npm, cargo and uv, with `container` as the
place and `FetchRunner` as the fetch runner: `AGENTWORKSPACE_ECOSYSTEM_IMAGE=<image>
go test -tags docker ./container/ -run DockerEcosystem -timeout 60m`. It skips
when the variable is unset. The image must already be on the docker host and
hold go, node and npm, cargo and rustup, uv, and a uv-managed python under
`UV_PYTHON_INSTALL_DIR`, which the test copies out as uv's warm interpreters;
`AGENTWORKSPACE_ECOSYSTEM_RUNTIME` names the runtime (runsc when docker lists
it, else runc). Each language's project is in `testdata/ecosystems`; its warm
caches are what a fetch of one dependency brings, from a fetch run first, so
the fetch needs that language's hosts reachable from this machine.

## Planned

- `Container`: a remote workspace whose server runs in a container.
- The built-in tools over a `Workspace` (`tools/`), when a second
  product wants them, and a persistent shell built on `Start`.

The design is dax's proposal (`docs/plans/proposals/agentworkspace-module.md`)
and the openhands-workspace study it came from.

## Development

```sh
make check    # gofmt, tidy, vet, deps, staticcheck, govulncheck, race tests, guard tests
```
