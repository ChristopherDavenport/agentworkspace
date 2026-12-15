package checkout

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// makeExecPlace makes a place over the fixture's folder, starting in workdir, and
// returns its id and its container's id as the manifest records it.
func makeExecPlace(t *testing.T, f *dockerFixture, workdir string) (string, string) {
	t.Helper()
	req := makeRequest(f.ws)
	req.Workdir = workdir
	made, err := f.m.Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	mf, err := ReadManifest(onlyPlace(t, f.state))
	if err != nil {
		t.Fatal(err)
	}
	return made.ID, mf.ContainerID
}

// TestExecArgvReachesAMadePlace: the argv runs the command in the place's
// container as the place's user, in its workdir, with the image's PATH and the
// place's HOME, then the request's own variables, then the argv.
func TestExecArgvReachesAMadePlace(t *testing.T) {
	f := newDockerFixture(t)
	id, cid := makeExecPlace(t, f, "a")
	argv, err := f.m.ExecArgv(context.Background(), id, ExecRequest{
		Argv: []string{"go", "test", "./..."}, Env: []string{"A=1"}, Interactive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker", "exec", "-i", "--user", currentUser(), "-w", filepath.Join(f.ws, "a"),
		"-e", "HOME=/home/agent", "-e", "PATH=" + fixedPATH, "-e", "A=1",
		cid, "go", "test", "./...",
	}
	if !slices.Equal(argv, want) {
		t.Errorf("ExecArgv =\n%q\nwant\n%q", argv, want)
	}
}

// TestExecArgvStdinIsOptIn: without Interactive there is no -i, and the place's
// workdir is the default directory.
func TestExecArgvStdinIsOptIn(t *testing.T) {
	f := newDockerFixture(t)
	id, cid := makeExecPlace(t, f, "")
	argv, err := f.m.ExecArgv(context.Background(), id, ExecRequest{Argv: []string{"ls"}})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(argv, "-i") {
		t.Errorf("ExecArgv without Interactive has -i: %q", argv)
	}
	if got, want := argv[len(argv)-2:], []string{cid, "ls"}; !slices.Equal(got, want) {
		t.Errorf("ExecArgv ends %q, want %q", got, want)
	}
	if i := slices.Index(argv, "-w"); i < 0 || argv[i+1] != f.ws {
		t.Errorf("ExecArgv works in %q, want the location %s", argv, f.ws)
	}
}

// TestExecArgvDirectory: a directory is the workdir when none is named, a relative
// one is taken from it, and an absolute one inside its tree is kept. One outside
// the tree is refused, relative or absolute.
func TestExecArgvDirectory(t *testing.T) {
	f := newDockerFixture(t)
	id, _ := makeExecPlace(t, f, "a")
	work := filepath.Join(f.ws, "a")
	tests := []struct {
		name    string
		dir     string
		want    string
		wantErr bool
	}{
		{name: "none is the workdir", want: work},
		{name: "dot is the workdir", dir: ".", want: work},
		{name: "relative inside", dir: "sub/dir", want: filepath.Join(work, "sub", "dir")},
		{name: "absolute inside", dir: filepath.Join(work, "x"), want: filepath.Join(work, "x")},
		{name: "relative escaping", dir: "../b", wantErr: true},
		{name: "relative escaping past the location", dir: "../../..", wantErr: true},
		{name: "absolute outside", dir: "/etc", wantErr: true},
		{name: "absolute sibling", dir: filepath.Join(f.ws, "b"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argv, err := f.m.ExecArgv(context.Background(), id, ExecRequest{Argv: []string{"ls"}, Dir: tt.dir})
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExecArgv error = %v, want error %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if i := slices.Index(argv, "-w"); i < 0 || argv[i+1] != tt.want {
				t.Errorf("ExecArgv works in %q, want %s", argv, tt.want)
			}
		})
	}
}

// TestExecArgvRefuses: each request the rules refuse gives an error, and names
// the variable when the request sets one the place sets.
func TestExecArgvRefuses(t *testing.T) {
	tests := []struct {
		name  string
		req   ExecRequest
		setup func(t *testing.T, f *dockerFixture, dir string)
		want  string
	}{
		{name: "no argv", req: ExecRequest{}, want: "argv"},
		{name: "HOME of the place", req: ExecRequest{Argv: []string{"ls"}, Env: []string{"HOME=/x"}}, want: "HOME"},
		{name: "PATH of the place", req: ExecRequest{Argv: []string{"ls"}, Env: []string{"PATH=/x"}}, want: "PATH"},
		{name: "env with no name", req: ExecRequest{Argv: []string{"ls"}, Env: []string{"SECRET"}}, want: "NAME=value"},
		{
			name: "ended", req: ExecRequest{Argv: []string{"ls"}},
			setup: func(t *testing.T, f *dockerFixture, dir string) {
				if err := UpdateManifest(onlyPlace(t, f.state), func(mf *Manifest) { mf.Ended = true }); err != nil {
					t.Fatal(err)
				}
			},
			want: "ended",
		},
		{
			name: "being returned", req: ExecRequest{Argv: []string{"ls"}},
			setup: func(t *testing.T, f *dockerFixture, dir string) {
				if err := UpdateManifest(onlyPlace(t, f.state), func(mf *Manifest) { mf.Returning = true }); err != nil {
					t.Fatal(err)
				}
			},
			want: "returned",
		},
		{
			name: "container stopped", req: ExecRequest{Argv: []string{"ls"}},
			setup: func(t *testing.T, f *dockerFixture, dir string) {
				f.docker.rules = append([]fakeRule{{has: "inspect -f", out: "false exited\n"}}, f.docker.rules...)
			},
			want: "no running container",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDockerFixture(t)
			id, _ := makeExecPlace(t, f, "")
			if tt.setup != nil {
				tt.setup(t, f, id)
			}
			_, err := f.m.ExecArgv(context.Background(), id, tt.req)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ExecArgv error = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// TestExecArgvRefusesAnUnknownOrInvalidID: an id that names no place, and one that
// is not the form a place id takes, are refused.
func TestExecArgvRefusesAnUnknownOrInvalidID(t *testing.T) {
	f := newDockerFixture(t)
	makeExecPlace(t, f, "")
	req := ExecRequest{Argv: []string{"ls"}}
	for _, id := range []string{"0123456789ab", "../escape", "ABCDEF012345"} {
		if _, err := f.m.ExecArgv(context.Background(), id, req); err == nil {
			t.Errorf("ExecArgv(%q) gave argv", id)
		}
	}
}

// TestExecArgvReleasesItsTurn: the place's turn is given back when ExecArgv returns,
// also when it refuses, so a later call on the place is not kept waiting.
func TestExecArgvReleasesItsTurn(t *testing.T) {
	f := newDockerFixture(t)
	id, _ := makeExecPlace(t, f, "")
	if _, err := f.m.ExecArgv(context.Background(), id, ExecRequest{Argv: []string{"ls"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ExecArgv(context.Background(), id, ExecRequest{}); err == nil {
		t.Fatal("ExecArgv with no argv gave argv")
	}
	f.m.mu.Lock()
	turns := len(f.m.turns)
	f.m.mu.Unlock()
	if turns != 0 {
		t.Errorf("%d turns are held after ExecArgv returns, want none", turns)
	}
}
