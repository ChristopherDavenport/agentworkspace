package agentworkspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// lost has a program of its own start script under bash through a Local and
// then end without closing it, as a killed one does, and returns the ref it
// took. It waits until the script has made the file up. What the test leaves of
// the group is killed at its end, while the leader is still the one started.
func lost(t *testing.T, dir, script string) (json.RawMessage, localRef) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartAndEnd$")
	cmd.Env = append(os.Environ(), "AGENTWORKSPACE_TEST_LOST="+dir, "AGENTWORKSPACE_TEST_SCRIPT="+script, "GORACE=atexit_sleep_ms=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ref"))
	if err != nil {
		t.Fatal(err)
	}
	var ref localRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if start, ok := startOf(ref.PGID); ok && start == ref.Start {
			syscall.Kill(-ref.PGID, syscall.SIGKILL)
		}
	})
	if ref.Kind != RefKindLocalGroup || ref.Host == "" || ref.Boot == "" || ref.PGID <= 1 || ref.Start == 0 {
		t.Fatalf("ref %s", raw)
	}
	if by, ok := starterOf(ref.Mark); !ok || by != cmd.Process.Pid {
		t.Fatalf("the mark of %s is not of the program that started it, %d", raw, cmd.Process.Pid)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "up")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the script was not up within 10s")
		}
	}
	return raw, ref
}

// TestStartAndEnd is the program lost runs, and nothing in the suite.
func TestStartAndEnd(t *testing.T) {
	dir := os.Getenv("AGENTWORKSPACE_TEST_LOST")
	if dir == "" {
		t.Skip("lost runs it")
	}
	l, err := NewLocal(dir, []string{"PATH=/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.Start(context.Background(), Command{Args: []string{"bash", "-c", os.Getenv("AGENTWORKSPACE_TEST_SCRIPT")}})
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := RefOf(p)
	if !ok {
		t.Fatal("a process Local started on Linux has no ref")
	}
	if err := os.WriteFile(filepath.Join(dir, "ref"), ref, 0o644); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

// sleeps is a script whose shell would write the file x if its sleep alone were
// ended.
const sleeps = "sleep 60 & touch up; wait; touch x"

// runs is whether pid is still the process started at start.
func runs(pid int, start uint64) bool {
	ps, ok := processes()
	p, there := ps[pid]
	return ok && there && p.start == start && !p.zombie
}

// with is ref with its member key set to v.
func with(t *testing.T, ref json.RawMessage, key string, v any) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ref, &m); err != nil {
		t.Fatal(err)
	}
	m[key] = v
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A fresh Local ends the group a lost process's ref names: nothing of the group
// is left, and what the leader was to do next is not done.
func TestEndRefEndsALostProcess(t *testing.T) {
	dir := t.TempDir()
	raw, ref := lost(t, dir, sleeps)
	fresh := freshLocal(t, dir)
	var what string
	var err error
	within(t, 15*time.Second, "EndRef", func() { what, err = EndRef(context.Background(), fresh, raw) })
	if err != nil || !strings.HasSuffix(what, "was ended") {
		t.Fatalf("EndRef: %q, %v", what, err)
	}
	if ps, ok := processes(); !ok || members(ps, ref.PGID) != 0 {
		t.Errorf("process group %d still has %d running", ref.PGID, members(ps, ref.PGID))
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); err == nil {
		t.Error("the shell ran on")
	}
	if what, err := fresh.EndRef(context.Background(), raw); err != nil || !strings.Contains(what, "already ended") {
		t.Errorf("EndRef again: %q, %v", what, err)
	}
}

func freshLocal(t *testing.T, dir string) *Local {
	t.Helper()
	l, err := NewLocal(dir, []string{"PATH=/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// A ref that is not that work, or not here, or that a workspace did not make of
// the process it names, ends nothing, says so, and is not an error.
func TestEndRefEndsNothingElse(t *testing.T) {
	dir := t.TempDir()
	raw, ref := lost(t, dir, sleeps)
	fresh := freshLocal(t, dir)

	// A process no workspace started, of which all but a mark can be read.
	other := exec.Command("sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	otherStart, ok := startOf(other.Process.Pid)
	if !ok {
		t.Fatal("no start time")
	}
	made := with(t, with(t, raw, "pgid", other.Process.Pid), "start", otherStart)

	// The work of a program that runs: this one.
	p, err := fresh.Start(context.Background(), Command{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	mine, ok := RefOf(p)
	if !ok {
		t.Fatal("no ref")
	}

	for _, c := range []struct {
		name, says string
		ref        json.RawMessage
	}{
		{"a later start", "another process", with(t, raw, "start", ref.Start+1)},
		{"another host", "not this one", with(t, raw, "host", ref.Host+"-elsewhere")},
		{"another boot", "restarted", with(t, raw, "boot", "00000000-0000-0000-0000-000000000000")},
		{"its program still runs", "still runs", mine},
		{"this program's group", "this program's own", with(t, raw, "pgid", syscall.Getpgrp())},
		{"no mark", "may still run", with(t, raw, "mark", "")},
		{"another mark", "may still run", with(t, raw, "mark", "1-00000000000000000000000000000000")},
		{"made up of a process no workspace started", "may still run", made},
		{"that, with no mark", "may still run", with(t, made, "mark", "")},
	} {
		t.Run(c.name, func(t *testing.T) {
			var what string
			var err error
			within(t, 15*time.Second, "EndRef", func() { what, err = fresh.EndRef(context.Background(), c.ref) })
			if err != nil || !strings.Contains(what, c.says) || !strings.Contains(what, "nothing was ended") {
				t.Errorf("EndRef: %q, %v; want %q", what, err, c.says)
			}
			if !runs(ref.PGID, ref.Start) {
				t.Error("the process no longer runs")
			}
			if !runs(other.Process.Pid, otherStart) {
				t.Error("the process no workspace started no longer runs")
			}
			if err := p.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("this program's process no longer runs: %v", err)
			}
		})
	}
}

// A made-up ref of what runs this program (a harness, its shell, or a group one
// of them is in) ends nothing, whatever mark it has: the table and the signals
// are fakes, so that a failure harms nobody.
func TestEndRefSparesWhatRunsThisProgram(t *testing.T) {
	boot, ok := bootID()
	if !ok {
		t.Skip("no boot ID")
	}
	self := os.Getpid()
	f := &fakeOS{table: map[int]procInfo{
		self:       {ppid: 1 << 25, pgrp: syscall.Getpgrp(), start: 9},
		1 << 25:    {ppid: 1<<25 + 1, pgrp: 1 << 25, start: 8},   // the harness
		1<<25 + 1:  {ppid: 1<<25 + 3, pgrp: 1<<25 + 2, start: 7}, // its shell, in a group
		1<<25 + 2:  {ppid: 1, pgrp: 1<<25 + 2, start: 6},         // that this leads
		1<<25 + 3:  {ppid: 1, pgrp: 1<<25 + 3, start: 5},         // the terminal
		1<<25 + 10: {ppid: 1 << 25, pgrp: 1<<25 + 10, start: 10}, // a sibling
	}}
	l := freshLocal(t, t.TempDir())
	l.sys = f.sys()
	l.sys.marked = func(int, string) bool { return true }
	for pid, start := range map[int]uint64{1 << 25: 8, 1<<25 + 2: 6, 1<<25 + 3: 5} {
		raw, _ := json.Marshal(localRef{Kind: RefKindLocalGroup, Host: l.host, Boot: boot, PGID: pid, Start: start, Mark: "1-00000000000000000000000000000000"})
		what, err := l.EndRef(context.Background(), raw)
		if err != nil || !strings.Contains(what, "nothing was ended") || len(f.sent) != 0 {
			t.Errorf("a ref of %d: %q, %v; signals %q", pid, what, err, f.sent)
		}
		f.sent = nil
	}
	l.sys = procOS{}
}

// The walk of any group signals neither this process's ancestors nor a group one
// of them is in, though they descend from the leader. A descendant that joined
// this process's group is signalled alone, and by a ref's walk not at all.
func TestTheWalkSparesThisProgramsLineage(t *testing.T) {
	self := os.Getpid()
	table := map[int]procInfo{
		100:       {ppid: 1, pgrp: 100, start: 1},
		1 << 25:   {ppid: 100, pgrp: 1 << 25, start: 8},     // an ancestor
		1<<25 + 1: {ppid: 1 << 25, pgrp: 1 << 25, start: 8}, // in the ancestor's group
		self:      {ppid: 1 << 25, pgrp: syscall.Getpgrp(), start: 9},
		1<<25 + 2: {ppid: 100, pgrp: syscall.Getpgrp(), start: 10}, // in this one's
		200:       {ppid: 100, pgrp: 200, start: 11},
	}
	for mark, want := range map[string][]string{
		"":  {"TERM -100", "TERM -200", fmt.Sprint("TERM ", 1<<25+1), fmt.Sprint("TERM ", 1<<25+2)},
		"m": {"TERM -100", "TERM -200", fmt.Sprint("TERM ", 1<<25+1)},
	} {
		f := &fakeOS{table: table}
		sys := f.sys()
		sys.marked = func(int, string) bool { return true }
		g := &group{pgid: 100, start: 1, sys: sys, mark: mark}
		g.signal(syscall.SIGTERM)
		slices.Sort(f.sent)
		if !slices.Equal(f.sent, want) {
			t.Errorf("mark %q: signals = %q, want %q", mark, f.sent, want)
		}
	}
}

// A ref's descendant that joined this program's group is left running, mark or
// none, and what EndRef says counts it.
func TestEndRefCountsWhatJoinedThisProgramsGroup(t *testing.T) {
	boot, ok := bootID()
	if !ok {
		t.Skip("no boot ID")
	}
	const leader, joined, away = 1<<25 + 1, 1<<25 + 2, 1<<25 + 3
	f := &fakeOS{table: map[int]procInfo{
		os.Getpid(): {ppid: 1, pgrp: syscall.Getpgrp(), start: 9},
		leader:      {ppid: 1, pgrp: leader, start: 1},
		joined:      {ppid: leader, pgrp: syscall.Getpgrp(), start: 2},
		away:        {ppid: leader, pgrp: away, start: 3},
	}}
	l := freshLocal(t, t.TempDir())
	l.sys = f.sys()
	l.sys.marked = func(int, string) bool { return true }
	send := l.sys.send
	l.sys.send = func(pid int, sig syscall.Signal) error {
		delete(f.table, max(pid, -pid))
		return send(pid, sig)
	}
	raw, _ := json.Marshal(localRef{Kind: RefKindLocalGroup, Host: l.host, Boot: boot, PGID: leader, Start: 1, Mark: "2-00000000000000000000000000000000"})
	what, err := l.EndRef(context.Background(), raw)
	l.sys = procOS{}
	if err != nil || !strings.Contains(what, "was ended; 1 that it started run on") {
		t.Errorf("EndRef: %q, %v", what, err)
	}
	slices.Sort(f.sent)
	if want := []string{fmt.Sprint("INT -", leader), fmt.Sprint("INT -", away)}; !slices.Equal(f.sent, want) {
		t.Errorf("signals = %q, want %q", f.sent, want)
	}
}

// What a command started is ended with it, though it joined the group of the
// program that runs the workspace.
func TestADescendantInThisProgramsGroupIsEnded(t *testing.T) {
	for name, end := range map[string]func(*Local, Process) error{
		"Process.Close": func(_ *Local, p Process) error { return p.Close() },
		"Local.Close":   func(l *Local, _ Process) error { return l.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			l := freshLocal(t, dir)
			p, err := l.Start(context.Background(), Command{
				Args: []string{"sh", "-c", `"$0" -test.run='^TestJoinGroup$' & wait; sleep 60`, os.Args[0]},
				Env:  []string{fmt.Sprint("AGENTWORKSPACE_TEST_JOIN=", syscall.Getpgrp())},
			})
			if err != nil {
				t.Fatal(err)
			}
			pid := 0
			for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
				b, _ := os.ReadFile(filepath.Join(dir, "joined"))
				pid, _ = strconv.Atoi(string(b))
				if time.Now().After(deadline) {
					t.Fatal("nothing joined the group within 10s")
				}
			}
			start, ok := startOf(pid)
			if !ok {
				t.Fatalf("process %d does not run", pid)
			}
			t.Cleanup(func() {
				if runs(pid, start) {
					syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			if ps, _ := processes(); ps[pid].pgrp != syscall.Getpgrp() {
				t.Fatalf("process %d is in group %d, not this program's %d", pid, ps[pid].pgrp, syscall.Getpgrp())
			}
			end(l, p)
			if runs(pid, start) {
				t.Error("a descendant in this program's group runs on")
			}
		})
	}
}

// TestJoinGroup is a program the test above has a command start, and nothing in
// the suite.
func TestJoinGroup(t *testing.T) {
	pgrp, err := strconv.Atoi(os.Getenv("AGENTWORKSPACE_TEST_JOIN"))
	if err != nil {
		t.Skip("another test runs it")
	}
	if err := syscall.Setpgid(0, pgrp); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("joining", []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("joining", "joined"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

// What left the group is ended only while its environment has the mark, and what
// has none is said to run on. A leader without it ends nothing.
func TestEndRefHoldsTheDescendantsToTheMark(t *testing.T) {
	pid := func(dir, name string) (int, uint64) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		start, ok := startOf(n)
		if !ok {
			t.Fatalf("%s, process %d, does not run", name, n)
		}
		t.Cleanup(func() {
			if runs(n, start) {
				syscall.Kill(n, syscall.SIGKILL)
			}
		})
		return n, start
	}
	t.Run("descendants", func(t *testing.T) {
		dir := t.TempDir()
		raw, _ := lost(t, dir, `setsid sh -c 'echo $$ > marked; exec sleep 60' &
setsid env -i PATH="$PATH" sh -c 'echo $$ > bare; exec sleep 60' &
while [ ! -s marked ] || [ ! -s bare ]; do sleep 0.05; done; touch up; wait`)
		marked, markedStart := pid(dir, "marked")
		bare, bareStart := pid(dir, "bare")
		what, err := freshLocal(t, dir).EndRef(context.Background(), raw)
		if err != nil || !strings.Contains(what, "was ended; 1 that it started run on") {
			t.Errorf("EndRef: %q, %v", what, err)
		}
		if runs(marked, markedStart) {
			t.Error("a descendant with the mark runs on")
		}
		if !runs(bare, bareStart) {
			t.Error("a descendant without the mark was ended")
		}
	})
	t.Run("leader", func(t *testing.T) {
		dir := t.TempDir()
		raw, ref := lost(t, dir, `exec env -i PATH="$PATH" sh -c 'touch up; exec sleep 60'`)
		what, err := freshLocal(t, dir).EndRef(context.Background(), raw)
		if err != nil || !strings.Contains(what, "nothing was ended, and it may still run") {
			t.Errorf("EndRef: %q, %v", what, err)
		}
		if !runs(ref.PGID, ref.Start) {
			t.Error("a process without the mark was ended")
		}
	})
}

// A ref's group is signalled by its ID only while the leader the ref names, or a
// member seen while it ran, still holds the ID.
func TestARefsReusedIDIsNotSignalled(t *testing.T) {
	f := &fakeOS{table: map[int]procInfo{100: {ppid: 1, pgrp: 100, start: 1}}}
	sys := f.sys()
	sys.marked = func(int, string) bool { return true }
	g := &group{pgid: 100, start: 1, sys: sys, mark: "m"}
	g.signal(syscall.SIGINT)
	f.table[100] = procInfo{ppid: 1, pgrp: 100, start: 9} // another, with the ID
	g.signal(syscall.SIGTERM)
	g.signal(syscall.SIGKILL)
	if want := []string{"INT -100"}; !slices.Equal(f.sent, want) {
		t.Errorf("signals = %q, want %q", f.sent, want)
	}
}

// A ref Local cannot read or act on is an error, and ends nothing.
func TestEndRefRefuses(t *testing.T) {
	dir := t.TempDir()
	raw, ref := lost(t, dir, sleeps)
	fresh, closed := freshLocal(t, dir), freshLocal(t, dir)
	closed.Close()
	for _, c := range []struct {
		name string
		l    *Local
		ref  json.RawMessage
		want error
	}{
		{"another kind", fresh, with(t, raw, "kind", "container-pid"), errors.ErrUnsupported},
		{"no kind", fresh, json.RawMessage(`{"pgid": 5}`), errors.ErrUnsupported},
		{"not JSON", fresh, json.RawMessage(`pgid 5`), fs.ErrInvalid},
		{"not an object", fresh, json.RawMessage(`[1]`), fs.ErrInvalid},
		{"no start", fresh, with(t, raw, "start", 0), fs.ErrInvalid},
		{"the init group", fresh, with(t, raw, "pgid", 1), fs.ErrInvalid},
		{"a pgid that is not a number", fresh, with(t, raw, "pgid", "12"), fs.ErrInvalid},
		{"a mark that is none", fresh, with(t, raw, "mark", "x"), fs.ErrInvalid},
		{"a closed Local", closed, raw, fs.ErrClosed},
	} {
		t.Run(c.name, func(t *testing.T) {
			if what, err := c.l.EndRef(context.Background(), c.ref); !errors.Is(err, c.want) {
				t.Errorf("EndRef: %q, %v; want %v", what, err, c.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fresh.EndRef(ctx, raw); !errors.Is(err, context.Canceled) {
		t.Errorf("EndRef with an ended context: %v", err)
	}
	if !runs(ref.PGID, ref.Start) {
		t.Error("the process no longer runs")
	}
}

// Without a process table nothing can tell a group from a later one:
// a process has no ref, and a ref taken before ends nothing.
func TestEndRefWithoutProcessTable(t *testing.T) {
	dir := t.TempDir()
	fresh := freshLocal(t, dir)
	p, err := fresh.Start(context.Background(), Command{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := RefOf(p)
	if !ok {
		t.Fatal("no ref")
	}
	WithoutProcessTable(t)
	if ref, ok := RefOf(p); ok {
		t.Errorf("a ref without a process table: %s", ref)
	}
	if what, err := fresh.EndRef(context.Background(), raw); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("EndRef: %q, %v", what, err)
	}
	if err := p.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the process no longer runs: %v", err)
	}
}

// A group whose leader has exited ends nothing, though members of it
// run: once its last process exits its ID can be given to another
// group, so nothing tells what is left from a later group's.
func TestEndRefLeavesALeaderlessGroup(t *testing.T) {
	dir := t.TempDir()
	raw, ref := lost(t, dir, sleeps)
	fresh := freshLocal(t, dir)
	sent := 0
	fresh.sys = procOS{
		table: func() (map[int]procInfo, bool) {
			return map[int]procInfo{ref.PGID + 1: {ppid: 1, pgrp: ref.PGID, start: ref.Start + 5}}, true
		},
		send: func(int, syscall.Signal) error { sent++; return nil },
	}
	what, err := fresh.EndRef(context.Background(), raw)
	if err != nil || !strings.Contains(what, "cannot be told") || sent != 0 {
		t.Errorf("EndRef: %q, %v, %d signals sent", what, err, sent)
	}
}
