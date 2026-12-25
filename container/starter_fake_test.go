package container

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// hostDocker is a fake EnvDocker whose containers are processes of this
// machine: it implements the docker commands a Starter gives (create, cp, start,
// kill, inspect, rm, and the listings Sweep reads) over an
// agentworkspace.Local, so workspacetest.RunStarter runs without docker. A
// container "image" is the host: a program is a file of this machine, the work
// directory and the mounts are where they are, and a container's end ends
// everything its process started, as Local's own end does. A container's
// environment is what its create was given and nothing else.
//
// It records every call with the environment it was given, and has knobs for
// the failures a test needs. A call it does not know is an error, so a Starter
// that changes its commands fails here rather than passes.
type hostDocker struct {
	mu    sync.Mutex
	next  int
	boxes map[string]*hostBox // by id
	calls []hostCall
	holds map[string]*hostHold
	k     hostKnobs
}

// hostKnobs are the failures a test asks for, set with set before the call
// they touch and read under the fake's lock.
type hostKnobs struct {
	failCreate   string // create fails with this on standard error
	createLeaves bool   // a failing create leaves its container
	cpFail       string // cp fails with this on standard error
	noShell      bool   // cp finds no /bin/sh: the image has none
	startFail    string // start fails with this: the program never runs
	rmFail       string // rm fails with this: the container stays
	killFail     string // kill fails with this
	clientDies   bool   // start -a returns an error once the program runs, leaving it running
	noImage      bool   // image inspect says the image is not there
	endpoint     string // docker context inspect's answer; unixEndpoint when empty
	noSuchText   string // what a call that names a missing container says before its name; the older daemon's when empty
}

// noSuch is what docker says of a container that is not there: the daemon's
// "No such container" as docker 28 prints it, or knobs.noSuchText, which docker
// 29's "error: no such object: " is.
func (h *hostDocker) noSuch(ref string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.k.noSuchText != "" {
		return h.k.noSuchText + ref
	}
	return "Error response from daemon: No such container: " + ref
}

// vanish removes the container as something outside the starter does: its
// program is killed and it is gone from docker, with no call recorded.
func (h *hostDocker) vanish(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	boxes := slices.Collect(mapValues(h.boxes))
	h.mu.Unlock()
	if len(boxes) != 1 {
		t.Fatalf("%d containers, want one to remove", len(boxes))
	}
	b := boxes[0]
	h.mu.Lock()
	delete(h.boxes, b.id)
	h.mu.Unlock()
	b.kill(syscall.SIGKILL)
	reapBox(b.id)
}

// set changes the knobs.
func (h *hostDocker) set(f func(*hostKnobs)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(&h.k)
}

// hostCall is a docker call: its arguments and the environment it was given.
type hostCall struct {
	args []string
	env  []string
}

func (c hostCall) joined() string { return strings.Join(c.args, " ") }

// hostHold stops the next call of a subcommand until released or its context
// ends, so a test can act while a Start is in the middle.
type hostHold struct {
	reached chan struct{} // closed when a call is held
	release chan struct{}
}

// hostBox is a container of a hostDocker.
type hostBox struct {
	id, name string
	entry    string
	args     []string
	env      []string
	dir      string
	labels   map[string]string

	mu         sync.Mutex
	started    bool
	removed    bool // docker rm -f was run: a program that starts after it is killed
	running    bool
	exit       int
	errText    string // State.Error
	startedAt  time.Time
	lastSignal int
	local      *workspace.Local
	proc       workspace.Process
	exited     chan struct{} // closed when the program has ended
}

func newHostDocker(t *testing.T) *hostDocker {
	t.Helper()
	h := &hostDocker{boxes: map[string]*hostBox{}, holds: map[string]*hostHold{}}
	t.Cleanup(func() {
		h.mu.Lock()
		boxes := slices.Collect(mapValues(h.boxes))
		h.mu.Unlock()
		for _, b := range boxes {
			b.kill(syscall.SIGKILL)
			b.wait(5 * time.Second)
		}
	})
	return h
}

func mapValues[K comparable, V any](m map[K]V) func(func(V) bool) {
	return func(yield func(V) bool) {
		for _, v := range m {
			if !yield(v) {
				return
			}
		}
	}
}

func (h *hostDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return h.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

// boxCount is the number of containers that exist.
func (h *hostDocker) boxCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.boxes)
}

// recorded is the calls so far.
func (h *hostDocker) recorded() []hostCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// callsOf is the calls of subcommand sub.
func (h *hostDocker) callsOf(sub string) []hostCall {
	var out []hostCall
	for _, c := range h.recorded() {
		if len(c.args) > 0 && c.args[0] == sub {
			out = append(out, c)
		}
	}
	return out
}

func (h *hostDocker) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	h.mu.Lock()
	h.calls = append(h.calls, hostCall{args: slices.Clone(args), env: slices.Clone(env)})
	k := h.k
	var hd *hostHold
	if len(args) > 0 {
		hd = h.holds[args[0]]
		delete(h.holds, args[0])
	}
	h.mu.Unlock()
	if hd != nil {
		close(hd.reached)
		select {
		case <-hd.release:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	fail := func(msg string) (int, error) {
		io.WriteString(stderr, msg+"\n")
		return 1, nil
	}
	if len(args) == 0 {
		return fail("no command")
	}
	switch args[0] {
	case "context":
		ep := k.endpoint
		if ep == "" {
			ep = unixEndpoint
		}
		io.WriteString(stdout, ep+"\n")
	case "image":
		if k.noImage {
			return fail("Error response from daemon: No such image: " + args[len(args)-1])
		}
		io.WriteString(stdout, testImageID+"\n")
	case "create":
		return h.create(k, env, args, stderr, stdout)
	case "cp":
		return h.cp(k, args, stdout, stderr)
	case "start":
		return h.start(ctx, k, args, stdin, stdout, stderr)
	case "kill":
		return h.killCmd(k, args, stderr)
	case "inspect":
		return h.inspect(args, stdout, stderr)
	case "rm":
		return h.rm(k, args, stderr)
	case "ps":
		return h.ps(args, stdout)
	case "network":
		// Sweep looks for the egress of a container it removes: there is none.
		if len(args) > 1 && args[1] == "ls" {
			return 0, nil
		}
		return fail("hostDocker: unknown command " + strings.Join(args, " "))
	case "volume":
		// Sweep looks for the volumes of a place's services: there are none.
		if len(args) > 1 && args[1] == "ls" {
			return 0, nil
		}
		return fail("hostDocker: unknown command " + strings.Join(args, " "))
	default:
		return fail("hostDocker: unknown command " + strings.Join(args, " "))
	}
	return 0, nil
}

// create parses docker create's flags: the ones that take no value are listed,
// every other flag takes one. -e NAME takes its value from the docker
// process's environment env, as docker does; a name not there is not set.
func (h *hostDocker) create(k hostKnobs, env, args []string, stderr, stdout io.Writer) (int, error) {
	b := &hostBox{labels: map[string]string{}, exited: make(chan struct{})}
	i := 1
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch a := args[i]; a {
		case "-i", "--init", "--read-only":
		default:
			i++
			if i >= len(args) {
				io.WriteString(stderr, "flag needs an argument\n")
				return 125, nil
			}
			v := args[i]
			switch a {
			case "--name":
				b.name = v
			case "-w":
				b.dir = v
			case "--entrypoint":
				b.entry = v
			case "--label":
				k, val, _ := strings.Cut(v, "=")
				b.labels[k] = val
			case "-e":
				if strings.Contains(v, "=") {
					b.env = append(b.env, v)
				} else if j := slices.IndexFunc(env, func(e string) bool { return strings.HasPrefix(e, v+"=") }); j >= 0 {
					b.env = append(b.env, env[j])
				}
			}
		}
	}
	if i >= len(args) {
		io.WriteString(stderr, "no image\n")
		return 125, nil
	}
	b.args = slices.Clone(args[i+1:])
	h.mu.Lock()
	defer h.mu.Unlock()
	if k.failCreate != "" {
		if k.createLeaves {
			h.next++
			b.id = fmt.Sprintf("%064x", h.next)
			h.boxes[b.id] = b
		}
		io.WriteString(stderr, k.failCreate+"\n")
		return 125, nil
	}
	for _, o := range h.boxes {
		if o.name == b.name {
			io.WriteString(stderr, "Error response from daemon: Conflict. The container name is already in use\n")
			return 125, nil
		}
	}
	h.next++
	b.id = fmt.Sprintf("%064x", h.next)
	h.boxes[b.id] = b
	io.WriteString(stdout, b.id+"\n")
	return 0, nil
}

// find is the container named by id or name.
func (h *hostDocker) find(ref string) *hostBox {
	h.mu.Lock()
	defer h.mu.Unlock()
	if b, ok := h.boxes[ref]; ok {
		return b
	}
	for _, b := range h.boxes {
		if b.name == ref {
			return b
		}
	}
	return nil
}

// cp is docker cp -L id:path -: a tar of the one file, its mode as the host
// has it, or the daemon's error for a path that is not there.
func (h *hostDocker) cp(k hostKnobs, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) != 4 || args[1] != "-L" || args[3] != "-" {
		io.WriteString(stderr, "hostDocker: cp is docker cp -L id:path -\n")
		return 125, nil
	}
	id, p, _ := strings.Cut(args[2], ":")
	if h.find(id) == nil {
		io.WriteString(stderr, h.noSuch(id)+"\n")
		return 1, nil
	}
	if k.cpFail != "" {
		io.WriteString(stderr, k.cpFail+"\n")
		return 1, nil
	}
	fi, err := os.Stat(p)
	if k.noShell && p == "/bin/sh" {
		err = os.ErrNotExist
	}
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		io.WriteString(stderr, "Error response from daemon: "+p+": not a directory\n")
		return 1, nil
	case err != nil && errors.Is(err, os.ErrNotExist):
		io.WriteString(stderr, "Error response from daemon: Could not find the file "+p+" in container "+id+"\n")
		return 1, nil
	case err != nil:
		io.WriteString(stderr, "Error response from daemon: "+err.Error()+"\n")
		return 1, nil
	}
	hdr, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		io.WriteString(stderr, err.Error()+"\n")
		return 1, nil
	}
	hdr.Name = fi.Name()
	tw := tar.NewWriter(stdout)
	// A write failing is the reader stopping after the header, as docker's is.
	if tw.WriteHeader(hdr) != nil || !fi.Mode().IsRegular() {
		return 0, nil
	}
	if f, err := os.Open(p); err == nil {
		io.Copy(tw, f)
		f.Close()
	}
	return 0, nil
}

// start is docker start -a [-i] id: the program runs as a process of this
// machine, in the container's directory, with its environment and nothing else,
// the stdin, stdout and stderr given. The call returns when the program has
// ended and its output is copied, with its exit code: 128 plus the signal that
// ended it, as docker's init gives it.
func (h *hostDocker) start(ctx context.Context, k hostKnobs, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	attach := slices.Contains(args, "-i")
	b := h.find(args[len(args)-1])
	if b == nil {
		io.WriteString(stderr, h.noSuch(args[len(args)-1])+"\n")
		return 1, nil
	}
	b.mu.Lock()
	if b.started {
		b.mu.Unlock()
		io.WriteString(stderr, "container is already started\n")
		return 1, nil
	}
	b.started = true
	b.mu.Unlock()
	fail := func(msg string) (int, error) {
		b.mu.Lock()
		b.errText = msg
		b.mu.Unlock()
		close(b.exited)
		io.WriteString(stderr, "Error response from daemon: "+msg+"\n")
		return 125, nil
	}
	if k.startFail != "" {
		return fail(k.startFail)
	}
	local, err := workspace.NewLocal(b.dir, nil)
	if err != nil {
		return fail("the work directory: " + err.Error())
	}
	// The program's own standard error goes to the client's.
	// The marker is the container's process namespace: whatever carries it is in
	// the container, and ends with it (reapBox).
	proc, err := local.Start(context.Background(), workspace.Command{Args: append([]string{b.entry}, b.args...), Env: append(slices.Clone(b.env), boxMarker+b.id), Stream: stderr})
	if err != nil {
		local.Close()
		return fail("exec: " + err.Error())
	}
	b.mu.Lock()
	b.local, b.proc, b.running, b.startedAt = local, proc, true, time.Now().UTC()
	if b.removed {
		// docker rm -f came while the program was starting: the container's end
		// takes it.
		b.lastSignal = int(syscall.SIGKILL)
		proc.Signal(syscall.SIGKILL)
	}
	b.mu.Unlock()

	go watchBox(b)
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		io.Copy(stdout, proc.Stdout())
	}()
	if attach && stdin != nil {
		go func() {
			io.Copy(proc.Stdin(), stdin)
			proc.Stdin().Close()
		}()
	} else {
		proc.Stdin().Close()
	}
	// The monitor is the container's end: the program's status, then everything it
	// started (Local ends the group with it).
	go func() {
		status, _ := proc.Wait()
		b.mu.Lock()
		if status < 0 {
			sig := b.lastSignal
			if sig == 0 {
				sig = int(syscall.SIGKILL)
			}
			status = 128 + sig
		}
		b.exit, b.running = status, false
		b.mu.Unlock()
		// The container's first process has ended, and the container's end takes
		// every process in it, whatever group or session it moved to.
		reapBox(b.id)
		select {
		case <-outDone:
		case <-time.After(2 * time.Second):
		}
		proc.Close()
		// The copy ends now that the pipe is closed: nothing writes to the
		// client's stdout once start has returned.
		<-outDone
		local.Close()
		close(b.exited)
	}()
	if k.clientDies {
		time.Sleep(100 * time.Millisecond)
		return -1, errors.New("docker: the client was killed")
	}
	select {
	case <-b.exited:
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.exit, nil
	case <-ctx.Done():
		// The client is killed; the container runs on.
		return -1, ctx.Err()
	}
}

// kill signals the container's program, as docker kill does.
func (b *hostBox) kill(sig syscall.Signal) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running || b.proc == nil {
		return false
	}
	b.lastSignal = int(sig)
	b.proc.Signal(sig)
	return true
}

// wait waits until the program has ended, or d.
func (b *hostBox) wait(d time.Duration) {
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-b.exited:
	case <-time.After(d):
	}
}

func (h *hostDocker) killCmd(k hostKnobs, args []string, stderr io.Writer) (int, error) {
	if len(args) != 4 || args[1] != "-s" {
		io.WriteString(stderr, "hostDocker: kill is docker kill -s N id\n")
		return 125, nil
	}
	if k.killFail != "" {
		io.WriteString(stderr, k.killFail+"\n")
		return 1, nil
	}
	b := h.find(args[3])
	if b == nil {
		io.WriteString(stderr, h.noSuch(args[3])+"\n")
		return 1, nil
	}
	var n int
	fmt.Sscan(args[2], &n)
	if !b.kill(syscall.Signal(n)) {
		io.WriteString(stderr, "Error response from daemon: Cannot kill container: "+args[3]+": container "+args[3]+" is not running\n")
		return 1, nil
	}
	return 0, nil
}

func (h *hostDocker) inspect(args []string, stdout, stderr io.Writer) (int, error) {
	b := h.find(args[len(args)-1])
	if b == nil {
		io.WriteString(stderr, h.noSuch(args[len(args)-1])+"\n")
		return 1, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if slices.Contains(args, "--type") {
		// List's row: name, id, running, labels.
		labels, _ := json.Marshal(b.labels)
		fmt.Fprintf(stdout, "/%s\t%s\t%t\t%s\n", b.name, b.id, b.running, labels)
		return 0, nil
	}
	started := "0001-01-01T00:00:00Z"
	if !b.startedAt.IsZero() {
		started = b.startedAt.Format(time.RFC3339Nano)
	}
	state, _ := json.Marshal(map[string]any{
		"Running": b.running, "ExitCode": b.exit, "Error": b.errText, "StartedAt": started,
	})
	stdout.Write(append(state, '\n'))
	return 0, nil
}

func (h *hostDocker) rm(k hostKnobs, args []string, stderr io.Writer) (int, error) {
	id := args[len(args)-1]
	b := h.find(id)
	if b == nil {
		io.WriteString(stderr, h.noSuch(id)+"\n")
		return 1, nil
	}
	if k.rmFail != "" {
		io.WriteString(stderr, k.rmFail+"\n")
		return 1, nil
	}
	b.mu.Lock()
	b.removed = true
	b.mu.Unlock()
	b.kill(syscall.SIGKILL)
	reapBox(b.id)
	b.wait(5 * time.Second)
	h.mu.Lock()
	delete(h.boxes, b.id)
	h.mu.Unlock()
	return 0, nil
}

// ps answers List's listing (ids) and findNamed's (name, id, state, the package's
// label and the owner label), for a name filter or every container.
func (h *hostDocker) ps(args []string, stdout io.Writer) (int, error) {
	var name string
	var wantLabels [][2]string // label=K or label=K=V; V is "" for any
	for i, a := range args {
		if a == "--filter" && i+1 < len(args) {
			if n, ok := strings.CutPrefix(args[i+1], "name=^"); ok {
				name = strings.TrimSuffix(n, "$")
			}
			if l, ok := strings.CutPrefix(args[i+1], "label="); ok {
				k, v, _ := strings.Cut(l, "=")
				wantLabels = append(wantLabels, [2]string{k, v})
			}
		}
	}
	h.mu.Lock()
	boxes := slices.Collect(mapValues(h.boxes))
	h.mu.Unlock()
	slices.SortFunc(boxes, func(a, b *hostBox) int { return strings.Compare(a.name, b.name) })
	names := strings.Contains(strings.Join(args, " "), "{{.Names}}")
	for _, b := range boxes {
		if name != "" && b.name != name {
			continue
		}
		have := true
		for _, kv := range wantLabels {
			if v, ok := b.labels[kv[0]]; !ok || (kv[1] != "" && v != kv[1]) {
				have = false
			}
		}
		if !have {
			continue
		}
		b.mu.Lock()
		state := "created"
		if b.running {
			state = "running"
		} else if b.started {
			state = "exited"
		}
		if names {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\n", b.name, b.id, state, b.labels[label], b.labels[OwnerLabel])
		} else {
			fmt.Fprintln(stdout, b.id)
		}
		b.mu.Unlock()
	}
	return 0, nil
}

// boxMarker is the environment variable that puts a process in a fake
// container: the fake has no process namespace, so what a container's end takes
// is every process whose environment carries its mark, as a program that
// started it leaves it to every child, setsid or not.
const boxMarker = "AGENTWORKSPACE_FAKE_BOX="

// reapBox kills every process of this machine whose environment carries the
// mark of the container id, as the end of a container's namespace does.
func reapBox(id string) {
	for pid := range markedProcs(id) {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// markedProcs are the pids of this machine's processes whose environment
// carries the mark of the container id, with their parents' pids.
func markedProcs(id string) map[int]int {
	mark := []byte(boxMarker + id)
	out := map[int]int{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		env, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(env, []byte{0}) {
			if bytes.Equal(kv, mark) {
				stat, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
				// pid (comm) state ppid ...; comm may hold spaces and parentheses.
				if i := bytes.LastIndexByte(stat, ')'); i >= 0 {
					if f := bytes.Fields(stat[i+1:]); len(f) >= 2 {
						ppid, _ := strconv.Atoi(string(f[1]))
						if string(f[0]) == "Z" {
							ppid = -ppid // a zombie: ended, not yet reaped
						}
						out[pid] = ppid
					}
				}
				break
			}
		}
	}
	return out
}

// watchBox is a container's init: when the container's first process, the one
// this process started, has ended, it ends what is left of the container, so a
// child that left the group does not outlive the program, as in a container.
func watchBox(b *hostBox) {
	main := 0
	for {
		select {
		case <-b.exited:
			return
		case <-time.After(10 * time.Millisecond):
		}
		procs := markedProcs(b.id)
		if main == 0 {
			for pid, ppid := range procs {
				if ppid == os.Getpid() {
					main = pid
				}
			}
			continue
		}
		if ppid, ok := procs[main]; !ok || ppid < 0 {
			reapBox(b.id)
			return
		}
	}
}
