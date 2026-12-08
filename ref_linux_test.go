package agentworkspace

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"
)

// lost starts `sleep 60; echo x` under bash through a Local of its own,
// waits until both are in the group, and returns the process and its
// ref. The test never closes the process, as a program killed while it
// ran never did; the Local's Close at the test's end is the backstop.
func lost(t *testing.T, dir string) (Process, json.RawMessage, localRef) {
	t.Helper()
	l, err := NewLocal(dir, []string{"PATH=/usr/bin:/bin"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	p, err := l.Start(context.Background(), Command{Args: []string{"bash", "-c", "sleep 60; echo x"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := RefOf(p)
	if !ok {
		t.Fatal("a process Local started on Linux has no ref")
	}
	var ref localRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	if ref.Kind != RefKindLocalGroup || ref.Host != l.host || ref.Boot == "" || ref.PGID <= 1 || ref.Start == 0 {
		t.Fatalf("ref %s", raw)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if ps, ok := processes(); ok && members(ps, ref.PGID) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bash and sleep were not both in the group within 5s")
		}
	}
	return p, raw, ref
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

// A fresh Local ends the group a lost process's ref names: the leader
// is killed before it writes, and nothing of its group is left.
func TestEndRefEndsALostProcess(t *testing.T) {
	dir := t.TempDir()
	p, raw, ref := lost(t, dir)
	fresh, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	var what string
	within(t, 15*time.Second, "EndRef", func() { what, err = EndRef(context.Background(), fresh, raw) })
	if err != nil || !strings.Contains(what, "was ended") {
		t.Fatalf("EndRef: %q, %v", what, err)
	}
	if ps, ok := processes(); !ok || members(ps, ref.PGID) != 0 {
		t.Errorf("process group %d still has %d running", ref.PGID, members(ps, ref.PGID))
	}
	var out []byte
	within(t, 5*time.Second, "reading the output", func() { out, _ = io.ReadAll(p.Stdout()) })
	if strings.Contains(string(out), "x") {
		t.Errorf("bash ran on to write %q", out)
	}
	var status int
	within(t, 5*time.Second, "Wait", func() { status, _ = p.Wait() })
	if status == 0 {
		t.Errorf("bash exited 0; a signal should have ended it")
	}
	if what, err := fresh.EndRef(context.Background(), raw); err != nil || !strings.Contains(what, "already ended") {
		t.Errorf("EndRef again: %q, %v", what, err)
	}
}

// A ref that is not that work, or not here, ends nothing, says so, and
// is not an error.
func TestEndRefEndsNothingElse(t *testing.T) {
	dir := t.TempDir()
	p, raw, ref := lost(t, dir)
	fresh, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	for _, c := range []struct {
		name, says string
		ref        json.RawMessage
	}{
		{"a later start", "another process", with(t, raw, "start", ref.Start+1)},
		{"another host", "not this one", with(t, raw, "host", ref.Host+"-elsewhere")},
		{"another boot", "restarted", with(t, raw, "boot", "00000000-0000-0000-0000-000000000000")},
		{"this program's group", "this program's own", with(t, raw, "pgid", syscall.Getpgrp())},
	} {
		t.Run(c.name, func(t *testing.T) {
			var what string
			var err error
			within(t, 5*time.Second, "EndRef", func() { what, err = fresh.EndRef(context.Background(), c.ref) })
			if err != nil || !strings.Contains(what, c.says) || !strings.Contains(what, "nothing was ended") {
				t.Errorf("EndRef: %q, %v; want %q", what, err, c.says)
			}
			if err := p.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("the process no longer runs: %v", err)
			}
		})
	}
}

// A ref Local cannot read or act on is an error, and ends nothing.
func TestEndRefRefuses(t *testing.T) {
	dir := t.TempDir()
	p, raw, _ := lost(t, dir)
	fresh, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	defer fresh.Close()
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
	if err := p.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the process no longer runs: %v", err)
	}
}

// Without a process table nothing can tell a group from a later one:
// a process has no ref, and a ref taken before ends nothing.
func TestEndRefWithoutProcessTable(t *testing.T) {
	dir := t.TempDir()
	p, raw, _ := lost(t, dir)
	WithoutProcessTable(t)
	if ref, ok := RefOf(p); ok {
		t.Errorf("a ref without a process table: %s", ref)
	}
	fresh, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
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
	_, raw, ref := lost(t, dir)
	fresh, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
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
