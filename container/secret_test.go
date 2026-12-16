package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// secretValue is the value every test here treats as a secret: it must be in
// no command line and in no error.
const secretValue = "hunter2-s3cret-value"

// envCall is a docker call that was given variables for its environment.
type envCall struct {
	args string // the arguments, joined by spaces
	env  []string
}

// envFake is a fakeDocker that is also an EnvDocker: it records the
// environment of each call it was given one for.
type envFake struct {
	*fakeDocker
	emu      sync.Mutex
	envCalls []envCall
}

func newEnvFake(rules []*rule) *envFake { return &envFake{fakeDocker: &fakeDocker{rules: rules}} }

func (f *envFake) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	f.emu.Lock()
	f.envCalls = append(f.envCalls, envCall{args: strings.Join(args, " "), env: slices.Clone(env)})
	f.emu.Unlock()
	return f.fakeDocker.Run(ctx, args, stdin, stdout, stderr)
}

// secretConfig is the test configuration with TOKEN secret and set to
// secretValue in its Env beside a plain variable.
func secretConfig() Config {
	c := testConfig()
	c.Env = []string{"PLAIN=1", "TOKEN=" + secretValue}
	c.SecretEnv = []string{"TOKEN"}
	return c
}

// TestSecretsStayOutOfTheCommandLines runs each lifecycle call that carries a
// secret over a fake docker, from Config.Env and from a command's env, and
// pins that no recorded command line holds the value, that the command line
// names the variable as -e NAME, and that only the command that was given the
// variable has its value in the docker environment, and only its own.
func TestSecretsStayOutOfTheCommandLines(t *testing.T) {
	fastPolls(t)
	ctx := context.Background()
	tok := func(v string) string { return "TOKEN=" + v }
	tests := []struct {
		name string
		cfg  Config
		run  func(t *testing.T, cfg Config, opts []Option)
		// wantEnv is the docker call prefix and the environment each call
		// that was given one has, in order.
		wantEnv []envCall
		// wantFlags is the fragment each such call's arguments must hold.
		wantFlags []string
	}{
		{
			name: "New, a secret in Config.Env",
			cfg:  secretConfig(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				c, err := New(ctx, cfg, opts...)
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Close(ctx); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "run -d", env: []string{tok(secretValue)}}},
			wantFlags: []string{"-e PLAIN=1 -e TOKEN "},
		},
		{
			name: "New and Exec, a secret in the command's env",
			cfg: func() Config {
				c := secretConfig()
				c.Env = []string{"PLAIN=1"}
				return c
			}(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				c, err := New(ctx, cfg, opts...)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := c.Exec(ctx, []string{"env"}, []string{tok(secretValue), "OTHER=2"}, "", nil); err != nil {
					t.Fatal(err)
				}
				if err := c.Close(ctx); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "exec -i", env: []string{tok(secretValue)}}},
			wantFlags: []string{"-e TOKEN -e OTHER=2 abc123 env"},
		},
		{
			name: "New and ExecStream, a secret in both",
			cfg:  secretConfig(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				c, err := New(ctx, cfg, opts...)
				if err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if _, err := c.ExecStream(ctx, []string{"env"}, []string{tok("exec-" + secretValue)}, "", strings.NewReader("in"), &out, &out); err != nil {
					t.Fatal(err)
				}
				if err := c.Close(ctx); err != nil {
					t.Fatal(err)
				}
			},
			// Each call gets its own value: the exec's is not New's.
			wantEnv: []envCall{
				{args: "run -d", env: []string{tok(secretValue)}},
				{args: "exec -i", env: []string{tok("exec-" + secretValue)}},
			},
			wantFlags: []string{"-e PLAIN=1 -e TOKEN ", "-e TOKEN abc123 env"},
		},
		{
			name: "Run",
			cfg:  secretConfig(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				if _, _, _, err := Run(ctx, cfg, []string{"env"}, nil, opts...); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "run --rm", env: []string{tok(secretValue)}}},
			wantFlags: []string{"-e PLAIN=1 -e TOKEN "},
		},
		{
			name: "RunStream",
			cfg:  secretConfig(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				var out bytes.Buffer
				if _, err := RunStream(ctx, cfg, []string{"env"}, strings.NewReader("in"), &out, &out, opts...); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "run --rm", env: []string{tok(secretValue)}}},
			wantFlags: []string{"-e PLAIN=1 -e TOKEN "},
		},
		{
			name: "a secret given twice is passed once, with the last value",
			cfg: func() Config {
				c := secretConfig()
				c.Env = []string{"TOKEN=first-" + secretValue, "PLAIN=1", "TOKEN=" + secretValue}
				return c
			}(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				if _, _, _, err := Run(ctx, cfg, []string{"env"}, nil, opts...); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "run --rm", env: []string{tok(secretValue)}}},
			wantFlags: []string{"-e TOKEN -e PLAIN=1 --memory"},
		},
		{
			name: "a secret with an empty value",
			cfg: func() Config {
				c := secretConfig()
				c.Env = []string{"TOKEN="}
				return c
			}(),
			run: func(t *testing.T, cfg Config, opts []Option) {
				if _, _, _, err := Run(ctx, cfg, []string{"env"}, nil, opts...); err != nil {
					t.Fatal(err)
				}
			},
			wantEnv:   []envCall{{args: "run --rm", env: []string{"TOKEN="}}},
			wantFlags: []string{"-e TOKEN --memory"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newEnvFake(startRules())
			_, opts := testOpts(t, f.fakeDocker)
			opts = []Option{WithDocker(f), opts[1]}
			tt.run(t, tt.cfg, opts)

			f.mu.Lock()
			calls := slices.Clone(f.calls)
			f.mu.Unlock()
			for _, c := range calls {
				if j := strings.Join(c, " "); strings.Contains(j, secretValue) || strings.Contains(j, "hunter2") {
					t.Errorf("a docker command line holds the secret's value: %q", j)
				}
			}
			f.emu.Lock()
			got := slices.Clone(f.envCalls)
			f.emu.Unlock()
			if len(got) != len(tt.wantEnv) {
				t.Fatalf("calls with an environment = %+v, want %d of them: %+v", got, len(tt.wantEnv), tt.wantEnv)
			}
			for i, w := range tt.wantEnv {
				if !strings.HasPrefix(got[i].args, w.args) || !slices.Equal(got[i].env, w.env) {
					t.Errorf("call %d = %q with %q, want %q with %q", i, got[i].args, got[i].env, w.args, w.env)
				}
				if !strings.Contains(got[i].args, tt.wantFlags[i]) {
					t.Errorf("call %d's arguments %q lack %q", i, got[i].args, tt.wantFlags[i])
				}
			}
		})
	}
}

// TestASecretDoesNotLeakToOtherCommands: a container made with a secret runs
// the commands that follow with no environment of their own, so the value is
// in the docker environment of New's call alone.
func TestASecretDoesNotLeakToOtherCommands(t *testing.T) {
	fastPolls(t)
	f := newEnvFake(startRules())
	_, opts := testOpts(t, f.fakeDocker)
	opts = []Option{WithDocker(f), opts[1]}
	c, err := New(context.Background(), secretConfig(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.Exec(context.Background(), []string{"env"}, []string{"PLAIN=2"}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.envCalls) != 1 || !strings.HasPrefix(f.envCalls[0].args, "run -d") {
		t.Fatalf("calls with an environment = %+v, want New's run alone", f.envCalls)
	}
}

// TestTheExportedBuildersRefuseASecret: a builder that returns arguments
// alone refuses an entry whose name is secret, naming the variable and the
// lifecycle that carries it, and never saying its value; the same builder
// gives its arguments when no entry has a secret's name.
func TestTheExportedBuildersRefuseASecret(t *testing.T) {
	secretEntry := []string{"TOKEN=" + secretValue}
	tests := []struct {
		name  string
		build func(withSecret bool) ([]string, error)
	}{
		{"RunArgs", func(s bool) ([]string, error) { return secretConfigFor(typical(), s).RunArgs() }},
		{"RunArgsVia", func(s bool) ([]string, error) { return secretConfigFor(allowed(), s).RunArgsVia(proxyAddr) }},
		{"OneShotArgs", func(s bool) ([]string, error) { return secretConfigFor(typical(), s).OneShotArgs([]string{"true"}) }},
		{"OneShotArgsVia", func(s bool) ([]string, error) {
			return secretConfigFor(allowed(), s).OneShotArgsVia(proxyAddr, []string{"true"})
		}},
		{"ExecArgv", func(s bool) ([]string, error) {
			return secretName(typical()).ExecArgv([]string{"ls"}, execEnv(s, secretEntry), "")
		}},
		{"ExecArgvStdin", func(s bool) ([]string, error) {
			return secretName(typical()).ExecArgvStdin([]string{"ls"}, execEnv(s, secretEntry), "", false)
		}},
		{"Container.ExecArgv", func(s bool) ([]string, error) {
			c := &Container{cfg: secretName(typical()), id: "abc123"}
			return c.ExecArgv([]string{"ls"}, execEnv(s, secretEntry), "")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.build(true)
			if err == nil {
				t.Fatal("the builder gave arguments for a secret entry")
			}
			// Container.ExecArgv is Config.ExecArgv's, on the container's id.
			for _, want := range []string{strings.TrimPrefix(tt.name, "Container."), "TOKEN", "lifecycle"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if strings.Contains(err.Error(), secretValue) {
				t.Errorf("error %q holds the value", err)
			}
			if _, err := tt.build(false); err != nil {
				t.Errorf("with no entry of a secret's name the builder = %v, want arguments", err)
			}
		})
	}
}

// secretConfigFor is c with TOKEN secret, and set to the secret value in Env
// when withSecret is, or with Env holding only a plain entry.
func secretConfigFor(c Config, withSecret bool) Config {
	c.SecretEnv = []string{"TOKEN"}
	if withSecret {
		c.Env = append(c.Env, "TOKEN="+secretValue)
	}
	return c
}

// secretName is c with TOKEN secret and no entry for it: the exec builders take
// the entry from a command's env.
func secretName(c Config) Config {
	c.SecretEnv = []string{"TOKEN"}
	return c
}

// execEnv is the command env the exec builders are given: the secret entry
// beside a plain one, or the plain one alone.
func execEnv(withSecret bool, secret []string) []string {
	if withSecret {
		return append([]string{"PLAIN=1"}, secret...)
	}
	return []string{"PLAIN=1"}
}

// TestValidateSecretEnv pins each refused SecretEnv name, and the names it
// allows. A name that is not a name is reported by its position, never by its
// text, which may be a value given by mistake.
func TestValidateSecretEnv(t *testing.T) {
	tests := []struct {
		name   string
		secret []string
		env    []string
		// want is a fragment of the error Validate reports; empty means
		// the configuration is valid.
		want string
	}{
		{name: "one name", secret: []string{"TOKEN"}},
		{name: "names beside entries of Env", secret: []string{"TOKEN", "API_KEY"}, env: []string{"TOKEN=x"}},
		{name: "a name that no entry of Env sets", secret: []string{"LATER"}, env: []string{"PLAIN=1"}},
		{name: "a name with an empty entry", secret: []string{"TOKEN"}, env: []string{"TOKEN="}},
		{name: "a name that only starts like a reserved one", secret: []string{"HOMEDIR", "PATHS", "DOCKERX", "LDX", "SSHX", "XDGX"}},
		{name: "no names", secret: nil},
		{name: "a name that starts with a digit", secret: []string{"1BAD"}, want: "secret environment entry 0 is not a variable name"},
		{name: "an empty name", secret: []string{"TOKEN", ""}, want: "secret environment entry 1 is not a variable name"},
		{name: "a name with a space", secret: []string{"A B"}, want: "secret environment entry 0 is not a variable name"},
		{name: "a name with a dash", secret: []string{"A-B"}, want: "secret environment entry 0 is not a variable name"},
		{name: "an entry given for a name", secret: []string{"TOKEN=" + secretValue}, want: "secret environment entry 0 is not a variable name"},
		{name: "a name given twice", secret: []string{"TOKEN", "OTHER", "TOKEN"}, want: `secret environment name "TOKEN" is given twice`},
		{name: "PATH", secret: []string{"PATH"}, want: `secret environment name "PATH" would change the docker command`},
		{name: "HOME", secret: []string{"HOME"}, want: `"HOME"`},
		{name: "TMPDIR", secret: []string{"TMPDIR"}, want: `"TMPDIR"`},
		{name: "HTTP_PROXY", secret: []string{"HTTP_PROXY"}, want: `"HTTP_PROXY"`},
		{name: "http_proxy", secret: []string{"http_proxy"}, want: `"http_proxy"`},
		{name: "HTTPS_PROXY", secret: []string{"HTTPS_PROXY"}, want: `"HTTPS_PROXY"`},
		{name: "https_proxy", secret: []string{"https_proxy"}, want: `"https_proxy"`},
		{name: "NO_PROXY", secret: []string{"NO_PROXY"}, want: `"NO_PROXY"`},
		{name: "no_proxy", secret: []string{"no_proxy"}, want: `"no_proxy"`},
		{name: "ALL_PROXY", secret: []string{"ALL_PROXY"}, want: `"ALL_PROXY"`},
		{name: "all_proxy", secret: []string{"all_proxy"}, want: `"all_proxy"`},
		{name: "DOCKER_HOST", secret: []string{"DOCKER_HOST"}, want: `"DOCKER_HOST"`},
		{name: "DOCKER_CONFIG", secret: []string{"DOCKER_CONFIG"}, want: `"DOCKER_CONFIG"`},
		{name: "LD_PRELOAD", secret: []string{"LD_PRELOAD"}, want: `"LD_PRELOAD"`},
		{name: "ld_library_path", secret: []string{"ld_library_path"}, want: `"ld_library_path"`},
		{name: "DYLD_INSERT_LIBRARIES", secret: []string{"DYLD_INSERT_LIBRARIES"}, want: `"DYLD_INSERT_LIBRARIES"`},
		{name: "SSH_AUTH_SOCK", secret: []string{"SSH_AUTH_SOCK"}, want: `"SSH_AUTH_SOCK"`},
		{name: "XDG_RUNTIME_DIR", secret: []string{"XDG_RUNTIME_DIR"}, want: `"XDG_RUNTIME_DIR"`},
		{name: "GODEBUG", secret: []string{"GODEBUG"}, want: `"GODEBUG"`},
		{name: "SSL_CERT_FILE", secret: []string{"SSL_CERT_FILE"}, want: `"SSL_CERT_FILE"`},
		{name: "ssl_cert_dir", secret: []string{"ssl_cert_dir"}, want: `"ssl_cert_dir"`},
		{name: "GLIBC_TUNABLES", secret: []string{"GLIBC_TUNABLES"}, want: `"GLIBC_TUNABLES"`},
		{name: "HOSTALIASES", secret: []string{"HOSTALIASES"}, want: `"HOSTALIASES"`},
		{name: "LOCALDOMAIN", secret: []string{"LOCALDOMAIN"}, want: `"LOCALDOMAIN"`},
		{name: "res_options", secret: []string{"res_options"}, want: `"res_options"`},
		{name: "BASH_ENV", secret: []string{"BASH_ENV"}, want: `"BASH_ENV"`},
		{name: "names that only start like the new ones", secret: []string{"SSL_CERT_FILES", "MY_BASH_ENV", "LOCALDOMAINS"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := typical()
			c.Env = append(c.Env, tt.env...)
			c.SecretEnv = tt.secret
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.want)
			}
			if strings.Contains(err.Error(), secretValue) {
				t.Fatalf("Validate() = %v, which holds a value", err)
			}
		})
	}
}

// TestASecretNeedsAnEnvDocker: a Docker that is not an EnvDocker is refused
// when a secret entry would be emitted, before anything is made: no docker
// call, no lock file. A listed name with no entry needs no EnvDocker.
func TestASecretNeedsAnEnvDocker(t *testing.T) {
	fastPolls(t)
	ctx := context.Background()
	tests := []struct {
		name string
		run  func(opts []Option) error
	}{
		{"New", func(opts []Option) error { _, err := New(ctx, secretConfig(), opts...); return err }},
		{"Run", func(opts []Option) error {
			_, _, _, err := Run(ctx, secretConfig(), []string{"env"}, nil, opts...)
			return err
		}},
		{"RunStream", func(opts []Option) error {
			_, err := RunStream(ctx, secretConfig(), []string{"env"}, nil, io.Discard, io.Discard, opts...)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDocker{rules: startRules()}
			dir, opts := testOpts(t, f)
			err := tt.run(opts)
			if !errors.Is(err, errNotEnvDocker) {
				t.Fatalf("%s = %v, want the refusal of a Docker that is not an EnvDocker", tt.name, err)
			}
			if strings.Contains(err.Error(), secretValue) {
				t.Fatalf("error %q holds the value", err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("docker was called %q, want no call", f.calls)
			}
			if files := lockFiles(t, dir); len(files) != 0 {
				t.Fatalf("lock files %q were made", files)
			}
		})
	}

	t.Run("Exec", func(t *testing.T) {
		f := &fakeDocker{rules: startRules()}
		_, opts := testOpts(t, f)
		cfg := secretConfig()
		cfg.Env = nil // no secret entry at New: a plain Docker makes the container
		c, err := New(ctx, cfg, opts...)
		if err != nil {
			t.Fatalf("New with a listed name and no entry = %v, want a container", err)
		}
		defer c.Close(ctx)
		before := len(f.callsWith(""))
		for _, run := range []func() error{
			func() error {
				_, _, _, err := c.Exec(ctx, []string{"env"}, []string{"TOKEN=" + secretValue}, "", nil)
				return err
			},
			func() error {
				_, err := c.ExecStream(ctx, []string{"env"}, []string{"TOKEN=" + secretValue}, "", nil, io.Discard, io.Discard)
				return err
			},
		} {
			err := run()
			if !errors.Is(err, errNotEnvDocker) || strings.Contains(err.Error(), secretValue) {
				t.Fatalf("Exec = %v, want the refusal, without the value", err)
			}
		}
		if n := len(f.callsWith("")); n != before {
			t.Fatalf("a refused exec made %d docker calls", n-before)
		}
		// An entry with no secret's name still runs on the plain Docker.
		if _, _, _, err := c.Exec(ctx, []string{"env"}, []string{"PLAIN=1"}, "", nil); err != nil {
			t.Fatalf("Exec of a plain entry = %v", err)
		}
	})
}

// TestNoErrorHoldsAnEnvironmentValue pins that the errors that quote an
// environment entry name it, or give its position, and never print its value,
// secret or not.
func TestNoErrorHoldsAnEnvironmentValue(t *testing.T) {
	const v = "hunter2"
	tests := []struct {
		name string
		err  func(t *testing.T) error
		// want is a fragment the error must hold, to show it is the error
		// that was meant.
		want string
	}{
		{"Validate, no equals sign", func(*testing.T) error {
			c := typical()
			c.Env = []string{v}
			return c.Validate()
		}, "environment entry 0 has no '='"},
		{"Validate, a bad name", func(*testing.T) error {
			c := typical()
			c.Env = []string{"1BAD=" + v}
			return c.Validate()
		}, `environment entry named "1BAD"`},
		{"Validate, no name", func(*testing.T) error {
			c := typical()
			c.Env = []string{"=" + v}
			return c.Validate()
		}, `environment entry named ""`},
		{"Validate, the proxy's variable", func(*testing.T) error {
			c := allowed()
			c.Env = []string{"HTTP_PROXY=" + v}
			return c.Validate()
		}, "sets HTTP_PROXY"},
		{"Validate, a value given as a secret name", func(*testing.T) error {
			c := typical()
			c.SecretEnv = []string{"KEY=" + v}
			return c.Validate()
		}, "secret environment entry 0"},
		{"ExecArgv, no equals sign", func(*testing.T) error {
			_, err := typical().ExecArgv([]string{"ls"}, []string{"PLAIN=1", v}, "")
			return err
		}, "environment entry 1 has no '='"},
		{"ExecArgvStdin, a bad name", func(*testing.T) error {
			_, err := typical().ExecArgvStdin([]string{"ls"}, []string{"1BAD=" + v}, "", true)
			return err
		}, `environment entry named "1BAD"`},
		{"ExecArgv, a secret", func(*testing.T) error {
			c := typical()
			c.SecretEnv = []string{"TOKEN"}
			_, err := c.ExecArgv([]string{"ls"}, []string{"TOKEN=" + v}, "")
			return err
		}, "TOKEN"},
		{"RunArgs, a secret", func(*testing.T) error {
			c := typical()
			c.SecretEnv = []string{"TOKEN"}
			c.Env = append(c.Env, "TOKEN="+v)
			_, err := c.RunArgs()
			return err
		}, "TOKEN"},
		{"ImageEnv, no equals sign", func(*testing.T) error {
			_, err := ImageEnv(context.Background(), &imageFake{out: `["` + v + `"]`}, "example.com/tools:1.2")
			return err
		}, "environment entry 0 has no '='"},
		{"ImageEnv, a bad name", func(*testing.T) error {
			_, err := ImageEnv(context.Background(), &imageFake{out: `["1BAD=` + v + `"]`}, "example.com/tools:1.2")
			return err
		}, `environment entry named "1BAD"`},
		{"New on a Docker that is not an EnvDocker", func(*testing.T) error {
			c := secretConfig()
			c.Env = []string{"TOKEN=" + v}
			_, err := New(context.Background(), c, WithDocker(&fakeDocker{}), WithLockDir(t.TempDir()))
			return err
		}, "EnvDocker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.err(t)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q lacks %q", err, tt.want)
			}
			if strings.Contains(err.Error(), v) {
				t.Errorf("error %q holds the value", err)
			}
		})
	}
}

// TestCLIRunEnv runs the CLI against a docker that prints the variable it was
// given and its arguments: RunEnv's entries reach docker's environment over the
// process's own, Run gives it only the process's own, and a run of the
// lifecycle through the CLI carries a secret in the environment and not the
// command line.
func TestCLIRunEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake docker is a shell script")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
  context) echo "unix:///var/run/docker.sock" ;;
  rm) ;;
  *) echo "value=$AW_TEST_SECRET"; echo "args=$*" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AW_TEST_SECRET", "from-the-host")
	ctx := context.Background()

	t.Run("RunEnv puts the entry over the host's variable", func(t *testing.T) {
		var out bytes.Buffer
		exit, err := CLI{}.RunEnv(ctx, []string{"AW_TEST_SECRET=" + secretValue}, []string{"run", "-e", "AW_TEST_SECRET"}, nil, &out, nil)
		if err != nil || exit != 0 {
			t.Fatalf("RunEnv = exit %d, err %v", exit, err)
		}
		if want := "value=" + secretValue + "\nargs=run -e AW_TEST_SECRET\n"; out.String() != want {
			t.Fatalf("output %q, want %q", out.String(), want)
		}
	})
	t.Run("RunEnv with no entries is Run", func(t *testing.T) {
		var out, out2 bytes.Buffer
		if _, err := (CLI{}).RunEnv(ctx, nil, []string{"run"}, nil, &out, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := (CLI{}).Run(ctx, []string{"run"}, nil, &out2, nil); err != nil {
			t.Fatal(err)
		}
		if want := "value=from-the-host\nargs=run\n"; out.String() != want || out2.String() != want {
			t.Fatalf("outputs %q and %q, want both %q", out.String(), out2.String(), want)
		}
	})
	t.Run("a run of the lifecycle carries a secret in the environment", func(t *testing.T) {
		cfg := secretConfig()
		cfg.Mounts = nil
		cfg.SecretEnv = []string{"AW_TEST_SECRET"}
		cfg.Env = []string{"AW_TEST_SECRET=" + secretValue}
		stdout, _, exit, err := Run(ctx, cfg, []string{"env"}, nil, WithDocker(CLI{}), WithLockDir(t.TempDir()))
		if err != nil || exit != 0 {
			t.Fatalf("Run = exit %d, err %v", exit, err)
		}
		out := string(stdout)
		if !strings.HasPrefix(out, "value="+secretValue+"\nargs=run --rm") || !strings.Contains(out, " -e AW_TEST_SECRET ") {
			t.Fatalf("output %q: want the value in docker's environment and -e AW_TEST_SECRET in its arguments", out)
		}
		if strings.Count(out, secretValue) != 1 {
			t.Fatalf("output %q holds the value more than once: it is in the command line", out)
		}
	})
}
