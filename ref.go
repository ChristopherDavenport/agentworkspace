package agentworkspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// Durable is a Process that can name itself in a form that outlives
// the program that started it: a ref a session records beside the work
// the process does, so that a later program, resuming that session
// after this one was killed without closing the process, can end what
// it left running (Reaper). It is experimental, after agenttool's RFC
// 0002 (Tasks and Events, Part I, "Refs"), and may change with it.
//
// A ref is a JSON object, opaque but for its "kind" member, a string
// naming its form, by which a program tells which workspace can act on
// it. A backend whose processes end with its client's session, as
// remote's, mcpworkspace's and the tunnel's do, has nothing a ref
// could name, and does not implement Durable.
type Durable interface {
	// Ref is the process's ref, and false when the workspace cannot
	// name it durably here. It names the process's work whether or not
	// the process has exited since.
	Ref() (ref json.RawMessage, ok bool)
}

// Reaper is a Workspace that can end what a ref names (Durable), when
// it is still the work the ref was taken of. It is experimental, as
// Durable is.
type Reaper interface {
	// EndRef ends what ref names, if it is still that work, by the
	// ladder every end of a process climbs, as far as the workspace's
	// Reach goes, and returns once it has ended. what says, in a
	// sentence, what it found and did: a ref of work that has ended,
	// or that can no longer be told from later work (another host,
	// another boot, an ID taken since), ends nothing, and what says so,
	// with no error. So does a ref of work whose program still runs, which
	// is the one to end it, and one that a workspace did not make, as far as
	// that can be told: a ref may come from a file somebody else wrote. err
	// is a ref this workspace cannot read or act on
	// (errors.ErrUnsupported: another kind, or no way here to tell the
	// work from later work, when nothing is signalled), a malformed one
	// (fs.ErrInvalid), or the context's, when it ended before anything
	// was signalled.
	EndRef(ctx context.Context, ref json.RawMessage) (what string, err error)
}

// RefOf is p's ref when p is Durable and can name itself, and false
// otherwise.
func RefOf(p Process) (json.RawMessage, bool) {
	d, ok := p.(Durable)
	if !ok {
		return nil, false
	}
	return d.Ref()
}

// EndRef ends what ref names in ws if ws is a Reaper (see
// Reaper.EndRef), and otherwise returns an error that errors.Is
// errors.ErrUnsupported.
func EndRef(ctx context.Context, ws Workspace, ref json.RawMessage) (string, error) {
	r, ok := ws.(Reaper)
	if !ok {
		return "", fmt.Errorf("agentworkspace: a %s workspace cannot end a process by its ref: %w", ws.Descriptor().Kind, errors.ErrUnsupported)
	}
	return r.EndRef(ctx, ref)
}

// RefKindLocalGroup is the kind of Local's ref: a process group on one
// machine's kernel, during one boot.
const RefKindLocalGroup = "local-pgid"

// localRef is Local's ref. A process Local starts leads a process
// group of its own, so its ID is the group's; the leader's start time
// and the kernel's boot tell that group from a later one given the same
// ID, and the host, Local's Descriptor().Host, tells this machine from
// another the session is resumed on.
type localRef struct {
	Kind string `json:"kind"`
	Host string `json:"host"`
	// Boot is the kernel's boot ID (/proc/sys/kernel/random/boot_id).
	Boot string `json:"boot"`
	PGID int    `json:"pgid"`
	// Start is the leader's start time, in clock ticks after the boot
	// (proc_pid_stat(5), field 22).
	Start uint64 `json:"start"`
	// Mark is what the process's environment was marked with as it was started
	// (newMark). The rest can be read of any process, so it alone says that a
	// workspace started this one. A ref made before v0.0.35 has none.
	Mark string `json:"mark,omitempty"`
}

// markVar is the variable of a started process's environment that holds its
// mark.
const markVar = "AGENTWORKSPACE_PROCESS"

// newMark is a new process's mark: this program's process ID, by which a ref is
// refused while the program lives (starterOf), and 128 random bits. It is ""
// where no ref could be made.
func newMark() string {
	if !procIsOurs() {
		return ""
	}
	var b [16]byte
	rand.Read(b[:]) // never fails
	return strconv.Itoa(os.Getpid()) + "-" + hex.EncodeToString(b[:])
}

// refEnv is env with mark, over a mark this program was itself started with.
func refEnv(env []string, mark string) []string {
	if mark == "" {
		return env
	}
	return processEnv(env, []string{markVar + "=" + mark})
}

// starterOf is the ID of the program that made mark, and false for what is no
// mark.
func starterOf(mark string) (int, bool) {
	pid, random, _ := strings.Cut(mark, "-")
	n, err := strconv.Atoi(pid)
	b, herr := hex.DecodeString(random)
	return n, err == nil && herr == nil && n > 0 && len(b) == 16
}

var (
	_ Reaper  = (*Local)(nil)
	_ Durable = (*localProcess)(nil)
)

// Ref names the process's group, on Linux while /proc is this
// process's own: kind RefKindLocalGroup, the workspace's host, the
// boot, the group's ID, its leader's start time, and the mark its
// environment has (AGENTWORKSPACE_PROCESS). Elsewhere (macOS,
// a /proc not its own) it is false: nothing here could tell the group
// from a later one.
func (p *localProcess) Ref() (json.RawMessage, bool) {
	boot, ok := bootID()
	if !ok || p.group.start == 0 || p.mark == "" || !procIsOurs() {
		return nil, false
	}
	b, err := json.Marshal(localRef{Kind: RefKindLocalGroup, Host: p.owner.host, Boot: boot, PGID: p.group.pgid, Start: p.group.start, Mark: p.mark})
	if err != nil {
		return nil, false
	}
	return b, true
}

// EndRef ends the process group a ref of Local's names (kind
// RefKindLocalGroup), when the ref names this host (Descriptor().Host)
// and this boot, and the group's leader still runs with the start time
// the ref recorded and the ref's mark in its environment: it climbs
// Local's ladder (SIGINT, SIGTERM, SIGKILL, a grace apart) over the group
// and, as far as Reach goes, the descendants that left it, as
// Process.Close does, and returns once they have ended. The ref comes from
// a Local of a program that has since ended.
//
// What a ref says is not trusted: it is kept in a record that may have
// been written or changed by others, and everything in it but the mark can be
// read of any process. The mark is random, so a ref that has the one in a
// process's environment was made of that process, by the workspace that
// started it, or by somebody who can read that environment, who can then
// signal the process without a ref. That is as much as a mark shows: one in the
// environment a process was started with is believed wherever it came from, so
// whoever sets the environment of a program (a project's .envrc, say) can plant
// one there, and a ref with it, and that process's ID, start time and boot,
// ends it. A descendant that left the group is held to the same mark, which it
// inherits, right before it is signalled, and one that joined this program's
// own group is not signalled; what says how many of either run on.
//
// What is not that work ends nothing, with no error, and what says
// why: another host; another boot, after which nothing of it runs; a
// program that started it and still runs, this one too, since the work
// is that program's to end (a session resumed or forked beside the one
// that runs has the same refs); this program or one it was started by, or
// a group either is in; a process without the mark, or whose
// environment cannot be read or no longer shows it, as that of a program
// that writes its title over its own (postgres, nginx, sshd), which no ref
// ever ends;
// a leader that has exited, or an ID another process now holds. A
// leader that has exited ends nothing even when members of its group
// still run: once a group's last process exits its ID can be given to
// another, so with the leader gone nothing tells what is left from a
// later group's.
//
// It reads /proc to tell, so it is errors.ErrUnsupported, signalling
// nothing, where /proc is not this process's own, and on macOS. The
// context is checked before anything is signalled; the end is bounded
// by the ladder and is not cut short by it. A closed Local refuses
// with fs.ErrClosed.
func (l *Local) EndRef(ctx context.Context, raw json.RawMessage) (string, error) {
	var kind struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &kind); err != nil {
		return "", fmt.Errorf("agentworkspace: a ref is a JSON object: %v: %w", err, fs.ErrInvalid)
	}
	if kind.Kind != RefKindLocalGroup {
		return "", fmt.Errorf("agentworkspace: a ref of kind %q is not Local's: %w", kind.Kind, errors.ErrUnsupported)
	}
	var ref localRef
	if err := json.Unmarshal(raw, &ref); err != nil || ref.PGID <= 1 || ref.Start == 0 || ref.Boot == "" {
		return "", fmt.Errorf("agentworkspace: a %s ref needs boot, pgid and start: %w", RefKindLocalGroup, fs.ErrInvalid)
	}
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return "", fs.ErrClosed
	}
	if ref.Host != l.host {
		return fmt.Sprintf("it ran on host %q, not this one (%q); nothing was ended", ref.Host, l.host), nil
	}
	boot, ok := bootID()
	if !ok {
		return "", fmt.Errorf("agentworkspace: no boot ID to tell this boot from the ref's: %w", errors.ErrUnsupported)
	}
	if boot != ref.Boot {
		return "the machine has restarted since it ran, so nothing of it runs; nothing was ended", nil
	}
	ps, ok := l.sys.procs()
	if !ok {
		return "", fmt.Errorf("agentworkspace: no process table here to tell process group %d from a later one: %w", ref.PGID, errors.ErrUnsupported)
	}
	if pids, groups := lineage(ps); pids[ref.PGID] || groups[ref.PGID] {
		return fmt.Sprintf("process group %d is this program's own, or that of one it was started by; nothing was ended", ref.PGID), nil
	}
	leader, ok := ps[ref.PGID]
	switch {
	case !ok:
		if members(ps, ref.PGID) > 0 {
			return fmt.Sprintf("the leader of process group %d has exited, and what is left of the group cannot be told from a later group's; nothing was ended", ref.PGID), nil
		}
		return "it had already ended; nothing was ended", nil
	case leader.start != ref.Start || leader.pgrp != ref.PGID:
		return fmt.Sprintf("process %d is another process now; nothing was ended", ref.PGID), nil
	}
	n := members(ps, ref.PGID)
	if n == 0 {
		return "it had already ended; nothing was ended", nil
	}
	if ref.Mark == "" {
		return fmt.Sprintf("the ref has no mark to tell that a workspace started process %d; nothing was ended, and it may still run", ref.PGID), nil
	}
	starter, ok := starterOf(ref.Mark)
	if !ok {
		return "", fmt.Errorf("agentworkspace: a %s ref's mark is not one: %w", RefKindLocalGroup, fs.ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !l.sys.hasMark(ref.PGID, ref.Start, ref.Mark) {
		return fmt.Sprintf("the environment of process %d does not show that a workspace started it as the ref says; nothing was ended, and it may still run", ref.PGID), nil
	}
	// The kernel gives a process another parent as its own ends, so while this
	// is still the leader's, the program that started it runs.
	if leader.ppid == starter {
		return fmt.Sprintf("the program that started it, process %d, still runs; nothing was ended", starter), nil
	}
	g := &group{pgid: ref.PGID, start: ref.Start, sys: l.sys, mark: ref.Mark}
	g.end(func(d time.Duration) bool {
		for deadline := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
			if running, ok := g.running(true); ok && !running {
				return true
			}
			if !time.Now().Before(deadline) {
				return false
			}
		}
	})
	what := "was ended"
	ps, ok = l.sys.procs()
	if ok && g.runningIn(ps, true) {
		what = "was killed, but something of it still runs"
	}
	alone := 0
	for pid, start := range g.alone {
		if p, ok := ps[pid]; ok && p.start == start && !p.zombie {
			alone++
		}
	}
	if alone > 0 {
		what += fmt.Sprintf("; %d that it started run on: nothing shows that they are its own, or they joined this program's group", alone)
	}
	return fmt.Sprintf("process group %d (%d running) %s", ref.PGID, n, what), nil
}

// members is how many processes of group pgid, in ps, are not zombies.
func members(ps map[int]procInfo, pgid int) int {
	n := 0
	for _, p := range ps {
		if p.pgrp == pgid && !p.zombie {
			n++
		}
	}
	return n
}
