package container

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// imageFake is a Docker that answers each call with out on its standard
// output, stderr on its standard error and exit as its code, or with err when
// it could not run. It records the argv of each call.
type imageFake struct {
	out    string
	stderr string
	exit   int
	err    error
	calls  [][]string
}

func (f *imageFake) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	f.calls = append(f.calls, slices.Clone(args))
	if f.err != nil {
		return -1, f.err
	}
	io.WriteString(stdout, f.out)
	io.WriteString(stderr, f.stderr)
	return f.exit, nil
}

// imageRef is an image reference the inspect calls are given.
const imageRef = "example.com/tools:1.2"

func TestImageEnv(t *testing.T) {
	wantArgs := []string{"image", "inspect", "--format", "{{json .Config.Env}}", imageRef}
	tests := []struct {
		name    string
		out     string
		exit    int
		stderr  string
		err     error
		want    []string
		wantErr string
	}{
		{name: "the image's entries", out: `["PATH=/usr/bin","GOFLAGS=-mod=readonly"]` + "\n", want: []string{"PATH=/usr/bin", "GOFLAGS=-mod=readonly"}},
		{name: "a value with an equals sign", out: `["A=b=c"]`, want: []string{"A=b=c"}},
		{name: "no entries", out: "null\n"},
		{name: "an empty list", out: "[]\n", want: []string{}},
		{name: "output that is not JSON", out: "PATH=/usr/bin", wantErr: "not a list of strings"},
		{name: "output that is an object", out: `{"PATH":"/usr/bin"}`, wantErr: "not a list of strings"},
		{name: "output that is empty", out: "", wantErr: "not a list of strings"},
		{name: "a list of numbers", out: `[1,2]`, wantErr: "not a list of strings"},
		{name: "an entry with no equals sign", out: `["NOEQUALS"]`, wantErr: `environment entry 0 has no '=', so it is not NAME=value`},
		{name: "an entry with a bad name", out: `["1BAD=x"]`, wantErr: `environment entry named "1BAD" is not NAME=value`},
		{name: "docker exits with an error", exit: 1, stderr: "Error: No such image\n", wantErr: "No such image"},
		{name: "docker cannot run", err: errors.New("no docker here"), wantErr: "no docker here"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &imageFake{out: tt.out, exit: tt.exit, stderr: tt.stderr, err: tt.err}
			got, err := ImageEnv(context.Background(), f, imageRef)
			if len(f.calls) != 1 || !slices.Equal(f.calls[0], wantArgs) {
				t.Fatalf("docker was given %q, want one call %q", f.calls, wantArgs)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ImageEnv() = %v, want an error containing %q", err, tt.wantErr)
				}
				if tt.err != nil && !errors.Is(err, tt.err) {
					t.Fatalf("ImageEnv() = %v, want docker's error passed through", err)
				}
				if got != nil {
					t.Fatalf("ImageEnv() gave %q with an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ImageEnv() = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("ImageEnv() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImageDigest(t *testing.T) {
	id := "sha256:" + strings.Repeat("ab", 32)
	wantArgs := []string{"image", "inspect", "--format", "{{.Id}}", imageRef}
	tests := []struct {
		name    string
		out     string
		exit    int
		stderr  string
		err     error
		want    string
		wantErr string
	}{
		{name: "the id", out: id + "\n", want: id},
		{name: "the id with no newline", out: id, want: id},
		{name: "output with a second line", out: id + "\n" + id + "\n", wantErr: "is not sha256:"},
		{name: "uppercase hex", out: "sha256:" + strings.Repeat("AB", 32), wantErr: "is not sha256:"},
		{name: "a digest of another algorithm", out: "sha512:" + strings.Repeat("ab", 32), wantErr: "is not sha256:"},
		{name: "63 hex digits", out: "sha256:" + strings.Repeat("ab", 31) + "a", wantErr: "is not sha256:"},
		{name: "65 hex digits", out: "sha256:" + strings.Repeat("ab", 32) + "a", wantErr: "is not sha256:"},
		{name: "a non-hex digit", out: "sha256:" + strings.Repeat("ab", 31) + "zz", wantErr: "is not sha256:"},
		{name: "no id", out: "", wantErr: "is not sha256:"},
		{name: "a bare hash", out: strings.Repeat("ab", 32), wantErr: "is not sha256:"},
		{name: "docker exits with an error", exit: 1, stderr: "Error: No such image\n", wantErr: "No such image"},
		{name: "docker cannot run", err: errors.New("no docker here"), wantErr: "no docker here"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &imageFake{out: tt.out, exit: tt.exit, stderr: tt.stderr, err: tt.err}
			got, err := ImageDigest(context.Background(), f, imageRef)
			if len(f.calls) != 1 || !slices.Equal(f.calls[0], wantArgs) {
				t.Fatalf("docker was given %q, want one call %q", f.calls, wantArgs)
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ImageDigest() = %v, want an error containing %q", err, tt.wantErr)
				}
				if tt.err != nil && !errors.Is(err, tt.err) {
					t.Fatalf("ImageDigest() = %v, want docker's error passed through", err)
				}
				if got != "" {
					t.Fatalf("ImageDigest() gave %q with an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ImageDigest() = %v", err)
			}
			if got != tt.want {
				t.Fatalf("ImageDigest() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestImageRefusesAnOption: an image reference docker would read as an option,
// or as nothing, is refused before docker is run.
func TestImageRefusesAnOption(t *testing.T) {
	for _, image := range []string{"", "-x", "--help", "a b"} {
		f := &imageFake{}
		if _, err := ImageEnv(context.Background(), f, image); err == nil {
			t.Errorf("ImageEnv(%q) gave no error", image)
		}
		if _, err := ImageDigest(context.Background(), f, image); err == nil {
			t.Errorf("ImageDigest(%q) gave no error", image)
		}
		if len(f.calls) != 0 {
			t.Errorf("docker was run for %q: %q", image, f.calls)
		}
	}
}

// TestImageNilDockerIsTheCLI: a nil Docker is the docker CLI, so with no docker
// on the PATH both functions fail by running it.
func TestImageNilDockerIsTheCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := ImageEnv(context.Background(), nil, imageRef); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("ImageEnv with a nil Docker = %v, want the docker CLI to fail", err)
	}
	if _, err := ImageDigest(context.Background(), nil, imageRef); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("ImageDigest with a nil Docker = %v, want the docker CLI to fail", err)
	}
}
