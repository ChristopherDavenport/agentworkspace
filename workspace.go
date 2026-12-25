// Package agentworkspace is where an agent's tools act: a file tree,
// processes, a working directory and an environment. A session runs
// over one Workspace, whichever machine it is on, and every tool that
// touches files or runs a command goes through it, so a tool written
// for one runs unchanged on another. Local is the working directory on
// this machine; a container or a remote runtime is another
// implementation of the same interface.
//
// The interface is the one the openhands-workspace study settled on: a
// small value with a file system, one-shot execution and a descriptor
// the session records. A workspace that can run a process for longer
// than one call, with pipes to it, is also a Starter.
//
// The package is pre-1.0: its API may change in a minor version.
package agentworkspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"time"
)

// ErrOutside is what a name that leaves the workspace gets, whether it
// names another directory outright, climbs out with "..", or goes out
// through a symbolic link. The one exception is a backend told to
// follow links into named directories, as Local is by WithFollowLinks:
// a link into one of them is followed, as though what it leads to were
// in the workspace, and every other way out is still ErrOutside. A
// read root (ReadRooted) is no exception: the workspace's own methods
// do not reach one, and ReadRootFS keeps a read inside the root it
// names by the same rule.
var ErrOutside = errors.New("path is outside the workspace")

// ErrCutShort is the error beside an Exec's Output when the command
// exited but something it left running still held its output open, so
// the wait for that output ended first: the Output holds what came
// before then, and the command's own exit status. It is
// exec.ErrWaitDelay too, as os/exec says the same of its own Cmd, and
// it crosses every wire as its own kind (RFC 0001 §2, cut-short).
var ErrCutShort error = cutShort{}

// cutShort is ErrCutShort's type: comparable, so errors.Is finds it,
// and exec.ErrWaitDelay by its Is.
type cutShort struct{}

func (cutShort) Error() string {
	return "the command exited, but something it left running held its output open"
}

func (cutShort) Is(target error) bool { return target == exec.ErrWaitDelay }

// Kinds a Descriptor names, as agentsession's env entry records them.
const (
	KindLocal     = "local"
	KindContainer = "container"
	KindRemote    = "remote"
)

// Workspace is where a session's tools act. Names given to it are
// fs.ValidPath names relative to Root; turning a path the model wrote
// into one is the tool's. Its methods are safe for concurrent use, and
// Root and Descriptor answer the same every time.
type Workspace interface {
	// Root is the absolute path of the working directory as the
	// workspace's own processes see it: the checkout on this machine,
	// /workspace in a container. It is what the model is told and what
	// the session records as its cwd. It is "" when the workspace does
	// not tell this side its root (a remote client whose principal may
	// not read), never a partial path: a caller tests for "" before it
	// joins a name with it or compares it with another.
	Root() string
	// FS reads the workspace's files. Opening a name never blocks: a
	// FIFO or a device opens, or fails, at once, and a tool checks what
	// it opened is a regular file. A name that leaves the workspace is
	// an error that errors.Is ErrOutside (a link into a followed
	// directory aside; see ErrOutside). An FS that can tell a link
	// from what it leads to implements fs.ReadLinkFS; one that cannot
	// leaves a check that must follow links unable to, and so asking.
	FS() fs.FS
	// WriteFile creates or replaces a regular file, creating the
	// directories above it. It refuses a FIFO or a device where the file
	// is, and does not block on one.
	WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error
	// Remove deletes a file or an empty directory.
	Remove(ctx context.Context, name string) error
	// Env is the environment every process in the workspace starts
	// with: what the workspace was given, a copy, with nothing added or
	// removed. A workspace keeps no credential out of it; leaving the
	// provider's key and other secrets out of what it is given is the
	// program's.
	Env() []string
	// Exec runs one command to completion in a fresh process. An exit
	// status other than zero is an Output, not an error. When
	// Command.Timeout ends the command, Exec returns its Output with
	// ExitCode -1 and TimedOut, and no error. When ctx ends first, Exec
	// ends the command and everything it started, and returns the
	// output collected so far, with ExitCode -1 and Interrupted, beside
	// ctx.Err(); a ctx that has ended before the command starts runs
	// nothing and gives no Output. When the command exits but something
	// it left running holds its output open past the wait for it, Exec
	// returns the output so far and the command's status beside an
	// error that is ErrCutShort.
	Exec(ctx context.Context, cmd Command) (*Output, error)
	// Descriptor is what the session records about where the tools ran.
	Descriptor() Descriptor
	// Close releases the workspace. It is used until Close and not after.
	Close() error
}

// Command is one process to run.
type Command struct {
	// Args is argv. Args[0] with no slash is looked up as execvp(3)
	// does, on the PATH of the environment the process starts with
	// (Workspace.Env, then Env), as the workspace's own processes see
	// the file system, never on this process's: a relative PATH entry,
	// the empty one included, is skipped, and with no PATH the name is
	// not found. One with a slash is used as it is, relative to Dir.
	// The process gets Args[0] as given. A program not found is an
	// error that is fs.ErrNotExist, on every backend and over every
	// wire, and nothing runs; Local's is exec.ErrNotFound too.
	Args []string
	// Dir is relative to Root; "" is Root. A Dir that leaves the
	// workspace, by name or through a link, is ErrOutside, and one that
	// is there but is not a directory fs.ErrInvalid, on every backend
	// and over every wire, and nothing runs.
	Dir string
	// Env is over Workspace.Env, name by name: an entry replaces the
	// workspace's of the same name, and a later entry an earlier one,
	// so each name reaches the process once.
	Env []string
	// Stdin is the process's standard input; nil is none. Start refuses
	// it: a started process's input is Process.Stdin.
	Stdin []byte
	// Timeout ends the process, and everything it started, after this
	// long; zero is no limit but the context's.
	Timeout time.Duration
	// Stream, when set, receives the output the caller is not otherwise
	// given, as it arrives. For Exec that is standard output and
	// standard error, interleaved, and Output holds neither. For Start
	// it is standard error, standard output being Process.Stdout; nil
	// discards it.
	//
	// The order an Exec's two outputs come in is the backend's:
	//
	//   - Local hands the process one pipe for both, so the Stream gets
	//     them in the order written.
	//   - container.Starter does the same inside the container, through
	//     its /bin/sh (container.JoinOutput says what that changes), so
	//     the order written is kept. In an image with no /bin/sh docker
	//     reads the two apart, and they can be reordered, inside a line
	//     too.
	//   - remote, and tunnel over it, send what the served workspace
	//     writes to its Stream, in that order: the served workspace's.
	//   - mcpworkspace's Exec carries the two apart, whatever it serves,
	//     so only each one's own order is kept.
	Stream io.Writer
	// Terminal, when set, runs the command, Start's alone, with a
	// pseudo-terminal of this size as its controlling terminal, in a
	// session of its own: Process.Stdin is the terminal's input and
	// Process.Stdout its output, standard error merged into it, and
	// what is written is echoed as the terminal echoes it. Closing
	// Stdin sends the terminal's end of file (^D). Resize changes the
	// size. A Stream is refused beside it, since standard error is in
	// the output, and Exec refuses it, since it gives the two apart. A
	// backend that cannot give a terminal refuses the start with
	// errors.ErrUnsupported; it never runs the command on pipes instead.
	Terminal *TerminalSize
}

// TerminalSize is a terminal's size in character cells.
type TerminalSize struct {
	Rows, Cols uint16
}

// Resizer is a Process that can change its terminal's size, as one
// started with Command.Terminal can; the process's foreground group is
// sent SIGWINCH.
type Resizer interface {
	Resize(size TerminalSize) error
}

// Resize changes the size of p's terminal, and is errors.ErrUnsupported
// for a process that was started without one.
func Resize(p Process, size TerminalSize) error {
	r, ok := p.(Resizer)
	if !ok {
		return fmt.Errorf("agentworkspace: a process with no terminal: %w", errors.ErrUnsupported)
	}
	return r.Resize(size)
}

// Output is how a process ended.
type Output struct {
	Stdout, Stderr []byte
	// ExitCode is the process's status; -1 when it was killed, or
	// ended by its timeout or its context.
	ExitCode int
	// TimedOut reports that Command.Timeout ended it.
	TimedOut bool
	// Interrupted reports that the end of Exec's context ended it. The
	// Output is then what the command wrote until its end, returned
	// beside the context's error.
	Interrupted bool
}

// Descriptor is what the session records about a workspace, in its env
// entry: agentsession's workspace members (kind, ref, host and
// instance, every fact that tells this file system from another the
// session could be resumed against) and the root, which is the entry's
// cwd. Each is a string a reader compares exactly; one that is empty
// is not written.
type Descriptor struct {
	// Kind is KindLocal, KindContainer or KindRemote.
	Kind string
	// Ref is what the workspace was made from or is reached by: a
	// container's image digest, a remote's endpoint. It is empty for
	// KindLocal. The machine and the instance are Host and Instance,
	// never Ref.
	Ref string
	// Host names the machine the file system is on, as the program
	// names it: a KindLocal workspace sets it to a name that tells this
	// machine from the others a session may be resumed on, and a
	// container one when its runtime is not on the agent's machine. A
	// host name lands in session files a program may publish.
	Host string
	// Instance names the file system among those Kind, Ref and Host
	// describe: a container's or a sandbox's ID, set whenever a restart
	// gives a new file system.
	Instance string
	// Root is Workspace.Root: absolute, or "" when it is withheld.
	Root string
}

// Starter is a Workspace that can run a process for longer than one
// call, with pipes to it: an MCP server over stdio, a persistent shell.
// It is an interface of its own, as fs.ReadLinkFS is beside fs.FS, so
// that a workspace that only stores files, or a runtime whose API runs
// one command at a time, is still a Workspace; a caller asks for it
// with a type assertion, or calls Start.
type Starter interface {
	Workspace
	// Start starts cmd and returns at once. The process lives no longer
	// than its owner: Process.Close, the end of ctx, cmd.Timeout and
	// the workspace's Close each end it and everything it started, and
	// when it exits by itself, what it started goes with it. A caller
	// that is done with it calls Close, even after it exited.
	Start(ctx context.Context, cmd Command) (Process, error)
}

// Reach is how far a Starter's end of a process reaches among what the
// process started. Every end (Process.Close, the context's, the
// timeout's, the workspace's Close, and Exec's) is meant to end every
// process the process started, directly or not, whatever group or
// session it moved to; a backend that cannot find some of them says
// which with its Reach, and a caller asks for it with ReachOf.
type Reach string

const (
	// ReachGroup is the process's group alone: a descendant that
	// called setsid or setpgid, or that a shell's job control put in a
	// group of its own, outlives the end.
	ReachGroup Reach = "group"
	// ReachDescendants is the group and every descendant found through
	// parent links when a signal is sent, whatever its group or
	// session. A descendant whose parent exited before any signal was
	// sent has been given to another parent, and is not found.
	ReachDescendants Reach = "descendants"
	// ReachAll is every descendant, orphaned or not, as when the
	// backend ends a PID namespace or a cgroup whole.
	ReachAll Reach = "all"
)

// ReachOf says how far ending a process started in ws reaches, as ws
// says with a Reach method, and "" when ws does not say. "" is not a
// claim of ReachAll.
func ReachOf(ws Workspace) Reach {
	if r, ok := ws.(interface{ Reach() Reach }); ok {
		return r.Reach()
	}
	return ""
}

// Process is a process started in a workspace. Its methods are safe
// for concurrent use: one goroutine may read Stdout while another
// writes Stdin and a third waits.
type Process interface {
	// Stdin is the process's standard input. Closing it is end of file
	// for the process.
	Stdin() io.WriteCloser
	// Stdout is the process's standard output. It reaches end of file
	// once the process and everything it started have closed it.
	Stdout() io.ReadCloser
	// Wait waits for the process to exit and returns its status, -1 if
	// a signal ended it. err is the context's error when the context or
	// Command.Timeout ended it, and otherwise nil unless waiting itself
	// failed; an exit status other than zero is not an error. Wait may
	// be called any number of times and returns the same each time.
	Wait() (status int, err error)
	// Signal sends sig to the process and to everything it started, as
	// far as the workspace's Reach goes. It is os.ErrProcessDone once
	// the process has exited.
	Signal(sig os.Signal) error
	// Close ends the process, if it is still running, and everything it
	// started, and releases the pipes. It first closes Stdin and gives
	// the process a moment to exit, as the MCP stdio transport's
	// shutdown asks, then climbs the ladder every end of a process
	// climbs (the context's, Command.Timeout's, Exec's): it interrupts
	// them (SIGINT), then terminates them (SIGTERM), then kills them
	// (SIGKILL), a moment apart. It returns once the process has
	// exited, and may be called more than once.
	Close() error
}

// Start starts cmd in ws if ws is a Starter, and otherwise returns an
// error that errors.Is errors.ErrUnsupported.
func Start(ctx context.Context, ws Workspace, cmd Command) (Process, error) {
	s, ok := ws.(Starter)
	if !ok {
		return nil, fmt.Errorf("agentworkspace: a %s workspace cannot start a process: %w", ws.Descriptor().Kind, errors.ErrUnsupported)
	}
	return s.Start(ctx, cmd)
}

// Read is fs.ReadFile on w's files, at most max bytes of a regular
// file: a FIFO, a device or a directory is an error, and so is a file
// over max.
func Read(w Workspace, name string, max int64) ([]byte, error) {
	f, err := w.FS().Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s is %d bytes, over the %d-byte limit", name, fi.Size(), max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}
