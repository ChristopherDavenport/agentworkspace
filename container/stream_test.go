package container

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestCapture pins the bounded result of a stream: all of it when it fits;
// past captureLimit, the first captureLimit bytes and a final line that says
// how many were kept, the whole never more than MaxOutput.
func TestCapture(t *testing.T) {
	marker := fmt.Sprintf("[output cut at %d bytes]\n", captureLimit)
	tests := []struct {
		name string
		data string
		// size, when set, is the length of data as a repeated byte.
		size int
		want func(data []byte) []byte
	}{
		{name: "empty", data: "", want: func([]byte) []byte { return nil }},
		{name: "short", data: "hello\n", want: func(d []byte) []byte { return d }},
		{name: "exactly the limit, no marker", size: captureLimit, want: func(d []byte) []byte { return d }},
		{name: "one past the limit, cut", size: captureLimit + 1, want: func(d []byte) []byte {
			return append(append(d[:captureLimit:captureLimit], '\n'), marker...)
		}},
		{name: "far past the limit, cut", size: MaxOutput + 100, want: func(d []byte) []byte {
			return append(append(d[:captureLimit:captureLimit], '\n'), marker...)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte(tt.data)
			if tt.size > 0 {
				data = bytes.Repeat([]byte("a"), tt.size)
			}
			var c capture
			// Written in chunks, as a stream arrives, and always reported
			// whole.
			for rest := data; len(rest) > 0; {
				chunk := rest[:min(4096, len(rest))]
				rest = rest[len(chunk):]
				if n, err := c.Write(chunk); n != len(chunk) || err != nil {
					t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(chunk))
				}
			}
			got := c.bytes()
			if want := tt.want(data); !bytes.Equal(got, want) {
				t.Fatalf("bytes: %d bytes, want %d bytes", len(got), len(want))
			}
			if len(got) > MaxOutput {
				t.Fatalf("a bounded result is %d bytes, more than MaxOutput %d", len(got), MaxOutput)
			}
		})
	}
}

// TestExecBoundsItsOutput: Exec's stdout is bounded with the marker, though
// the fake wrote more than that, and the exit code and error are unchanged.
func TestExecBoundsItsOutput(t *testing.T) {
	big := strings.Repeat("x", MaxOutput+1000)
	f := &fakeDocker{rules: []*rule{{prefix: "exec -i", outs: []string{big}}}}
	c := &Container{cfg: testConfig(), docker: f, id: "abc123"}
	out, _, exit, err := c.Exec(context.Background(), []string{"yes"}, nil, "", nil)
	if err != nil || exit != 0 {
		t.Fatalf("exit %d, err %v", exit, err)
	}
	if len(out) > MaxOutput || !bytes.HasSuffix(out, []byte(fmt.Sprintf("[output cut at %d bytes]\n", captureLimit))) {
		t.Fatalf("Exec kept %d bytes and ends %q", len(out), out[max(0, len(out)-60):])
	}
}

// TestExecStreamWritesThrough: ExecStream hands the command's output to the
// writers as docker writes it, and keeps nothing; a refused env is refused
// before docker runs.
func TestExecStreamWritesThrough(t *testing.T) {
	f := &fakeDocker{rules: []*rule{{prefix: "exec -i", outs: []string{"streamed\n"}, stderr: "warned\n", err: exitStatus(4)}}}
	c := &Container{cfg: testConfig(), docker: f, id: "abc123"}
	var out, errOut bytes.Buffer
	exit, err := c.ExecStream(context.Background(), []string{"sh"}, []string{"A=1"}, "", strings.NewReader("in"), &out, &errOut)
	if err != nil || exit != 4 {
		t.Fatalf("exit %d, err %v; want 4 and nil", exit, err)
	}
	if out.String() != "streamed\n" || errOut.String() != "warned\n" {
		t.Fatalf("out %q, err %q", out.String(), errOut.String())
	}
	if f.stdin != "in" {
		t.Fatalf("stdin %q", f.stdin)
	}

	if _, err := c.ExecStream(context.Background(), []string{"sh"}, []string{"SECRET"}, "", nil, &out, &errOut); err == nil {
		t.Fatal("an env entry with no '=' ran")
	}
	if got := f.callsWith("exec"); len(got) != 1 {
		t.Fatalf("docker ran for a refused env: %q", got)
	}
}

// TestRunStreamWritesThrough: RunStream streams a one-shot run's output and
// returns its exit code, and refuses an empty argv before docker runs.
func TestRunStreamWritesThrough(t *testing.T) {
	f := &fakeDocker{rules: []*rule{{prefix: "run --rm", outs: []string{"hi\n"}, stderr: "note\n", err: exitStatus(2)}}}
	var out, errOut bytes.Buffer
	exit, err := RunStream(context.Background(), testConfig(), []string{"echo", "hi"}, nil, &out, &errOut, WithDocker(f), WithLockDir(t.TempDir()))
	if err != nil || exit != 2 {
		t.Fatalf("exit %d, err %v; want 2 and nil", exit, err)
	}
	if out.String() != "hi\n" || errOut.String() != "note\n" {
		t.Fatalf("out %q, err %q", out.String(), errOut.String())
	}

	if _, err := RunStream(context.Background(), testConfig(), nil, nil, &out, &errOut, WithDocker(f)); err == nil {
		t.Fatal("RunStream with no argv ran")
	}
	if got := f.callsWith("run"); len(got) != 1 {
		t.Fatalf("docker ran for an empty argv: %q", got)
	}
}
