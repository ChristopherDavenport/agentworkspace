package container

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// attachInspectLabels is attachInspect with extra labels on the container.
func attachInspectLabels(t *testing.T, owner string, extra map[string]string) string {
	t.Helper()
	labels := map[string]string{"k": "v", OwnerLabel: owner}
	for k, v := range extra {
		labels[k] = v
	}
	return mustJSON(t, map[string]any{
		"Name":  "/aw-test",
		"Id":    "abc123",
		"Image": testImageID,
		"State": map[string]any{"Running": true},
		"Config": map[string]any{
			"Image": "example.com/tools:1.2", "User": "1000:1000", "WorkingDir": "/work", "Labels": labels,
		},
		"HostConfig": map[string]any{
			"NetworkMode": "none", "Runtime": "runsc", "NanoCpus": 2000000000, "Memory": 1073741824, "PidsLimit": 256,
		},
	})
}

// labelOf is the value of the --label key=... argument of the first call whose
// arguments start with prefix, and whether there was one.
func labelOf(f *fakeDocker, prefix, key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if !strings.HasPrefix(strings.Join(c, " "), prefix) {
			continue
		}
		for i, a := range c {
			if a == "--label" && i+1 < len(c) {
				if k, v, _ := strings.Cut(c[i+1], "="); k == key {
					return v, true
				}
			}
		}
	}
	return "", false
}

// TestNewRecordsTheSecretNamesAndAttachReadsThemBack: New puts the names of
// SecretEnv, never a value, in a label; Attach reads them back, so Exec on the
// attached container passes a listed name as -e NAME with its value in docker's
// environment, as Exec on the container New made does, and no docker command
// line of either holds the value.
func TestNewRecordsTheSecretNamesAndAttachReadsThemBack(t *testing.T) {
	fastPolls(t)
	ctx := context.Background()

	// New, with two secrets (one with a value in Env), over an EnvDocker.
	nf := newEnvFake(startRules())
	_, nopts := testOpts(t, nf.fakeDocker)
	nopts = []Option{WithDocker(nf), nopts[1]}
	cfg := secretConfig()
	cfg.SecretEnv = []string{"TOKEN", "OTHER_KEY"}
	made, err := New(ctx, cfg, nopts...)
	if err != nil {
		t.Fatal(err)
	}
	execNew := func(env []string) {
		t.Helper()
		if _, _, _, err := made.Exec(ctx, []string{"env"}, env, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	execNew([]string{"TOKEN=exec-" + secretValue, "PLAIN=2"})
	label, ok := labelOf(nf.fakeDocker, "run -d", SecretEnvLabel)
	if !ok || label != "TOKEN,OTHER_KEY" {
		t.Fatalf("New's label %s = %q (%v), want the names, TOKEN,OTHER_KEY", SecretEnvLabel, label, ok)
	}
	if strings.Contains(label, secretValue) {
		t.Fatal("the label holds a value")
	}
	newExec := lastExec(nf)
	made.Close(ctx)

	// Attach to a container carrying that label, as docker would hold it.
	af := newEnvFake(nil)
	dir, aopts := testOpts(t, af.fakeDocker)
	aopts = []Option{WithDocker(af), aopts[1]}
	af.rules = append(attachRules(attachInspectLabels(t, ownerIn(t, dir), map[string]string{SecretEnvLabel: label})),
		&rule{prefix: "exec -i", outs: []string{"ok\n"}})
	c, err := Attach(ctx, "abc123", aopts...)
	if err != nil {
		t.Fatal(err)
	}
	cfgBack := c.Config()
	if !slices.Equal(cfgBack.SecretEnv, []string{"TOKEN", "OTHER_KEY"}) {
		t.Errorf("SecretEnv = %v, want the label's names", cfgBack.SecretEnv)
	}
	if _, ok := cfgBack.Labels[SecretEnvLabel]; ok {
		t.Errorf("the attached labels %v keep the package's label", cfgBack.Labels)
	}
	if _, _, _, err := c.Exec(ctx, []string{"env"}, []string{"TOKEN=exec-" + secretValue, "PLAIN=2"}, "", nil); err != nil {
		t.Fatal(err)
	}
	// With no entry of a listed name nothing is passed for it: the container
	// holds what New gave it, and Exec on a New container does the same.
	if _, _, _, err := c.Exec(ctx, []string{"env"}, []string{"PLAIN=3"}, "", nil); err != nil {
		t.Fatal(err)
	}
	af.emu.Lock()
	envCalls := slices.Clone(af.envCalls)
	af.emu.Unlock()
	if len(envCalls) != 1 || !strings.HasPrefix(envCalls[0].args, "exec -i") || !slices.Equal(envCalls[0].env, []string{"TOKEN=exec-" + secretValue}) ||
		!strings.Contains(envCalls[0].args, "-e TOKEN -e PLAIN=2 abc123 env") {
		t.Fatalf("calls with an environment = %+v, want the first Exec's, -e TOKEN -e PLAIN=2 with the value in the environment", envCalls)
	}
	// The same command line as on the container New made, but for its target.
	if got := strings.ReplaceAll(envCalls[0].args, "abc123", "<id>"); got != strings.ReplaceAll(newExec, "abc123", "<id>") {
		t.Errorf("attached Exec's command line %q differs from New's container's %q", got, newExec)
	}
	af.mu.Lock()
	calls := slices.Clone(af.calls)
	af.mu.Unlock()
	for _, call := range calls {
		if j := strings.Join(call, " "); strings.Contains(j, secretValue) {
			t.Errorf("a docker command line holds the value: %q", j)
		}
	}
	if got := af.callsWith("exec -i --user 1000:1000 -w /work -e PLAIN=3 abc123 env"); len(got) != 1 {
		t.Errorf("the Exec with no secret entry: calls %q, want one with -e PLAIN=3 alone", got)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// lastExec is the arguments, joined, of the last exec call f ran.
func lastExec(f *envFake) string {
	f.emu.Lock()
	defer f.emu.Unlock()
	for i := len(f.envCalls) - 1; i >= 0; i-- {
		if strings.HasPrefix(f.envCalls[i].args, "exec -i") {
			return f.envCalls[i].args
		}
	}
	return ""
}

// TestAttachRefusesAMalformedSecretLabel: a SecretEnvLabel that is not a list of
// valid names, each once, is an error from Attach, which keeps no lock and ends
// nothing, and the error never quotes the label's value (it may be a secret put
// there by mistake).
func TestAttachRefusesAMalformedSecretLabel(t *testing.T) {
	for name, value := range map[string]string{
		"an empty entry":        "TOKEN,,OTHER",
		"a trailing comma":      "TOKEN,",
		"a name given twice":    "TOKEN,TOKEN",
		"not a name":            "1TOKEN",
		"a value":               "TOKEN=" + secretValue,
		"spaces":                "TOKEN, OTHER",
		"a name docker reads":   "TOKEN,PATH",
		"a prefix docker reads": "DOCKER_HOST",
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeDocker{}
			dir, opts := testOpts(t, f)
			f.rules = attachRules(attachInspectLabels(t, ownerIn(t, dir), map[string]string{SecretEnvLabel: value}))
			c, err := Attach(context.Background(), "abc123", opts...)
			if err == nil {
				c.Close(context.Background())
				t.Fatal("Attach accepted the label")
			}
			if !strings.Contains(err.Error(), SecretEnvLabel) {
				t.Errorf("Attach = %v, want an error naming the label", err)
			}
			if strings.Contains(err.Error(), secretValue) {
				t.Errorf("the error %q holds a value", err)
			}
			if got := f.callsWith("rm"); len(got) != 0 {
				t.Errorf("a refused Attach ended a container: %q", got)
			}
			if !lockFree(t, dir, "aw-test") {
				t.Error("a refused Attach kept the lock")
			}
		})
	}
}

// TestNewAlwaysSetsTheSecretLabel: a container inherits its image's labels, so
// New puts SecretEnvLabel on every container, empty when there are no secret
// names, over whatever the image says, and Attach reads an empty one as none.
func TestNewAlwaysSetsTheSecretLabel(t *testing.T) {
	fastPolls(t)
	ctx := context.Background()

	nf := newEnvFake(startRules())
	_, nopts := testOpts(t, nf.fakeDocker)
	nopts = []Option{WithDocker(nf), nopts[1]}
	cfg := secretConfig()
	cfg.SecretEnv = nil
	made, err := New(ctx, cfg, nopts...)
	if err != nil {
		t.Fatal(err)
	}
	defer made.Close(ctx)
	if label, ok := labelOf(nf.fakeDocker, "run -d", SecretEnvLabel); !ok || label != "" {
		t.Errorf("New with no SecretEnv: label %s = %q (%v), want it set and empty", SecretEnvLabel, label, ok)
	}

	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	f.rules = attachRules(attachInspectLabels(t, ownerIn(t, dir), map[string]string{SecretEnvLabel: ""}))
	c, err := Attach(ctx, "abc123", opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if got := c.Config(); len(got.SecretEnv) != 0 {
		t.Errorf("SecretEnv = %q, want none", got.SecretEnv)
	} else if _, ok := got.Labels[SecretEnvLabel]; ok {
		t.Errorf("the attached labels %v keep the package's label", got.Labels)
	}
}

// TestAnAttachedSecretNeedsAnEnvDocker: with a Docker that is not an EnvDocker,
// Exec on an attached container with a secret entry is an error, and nothing
// runs: the value never falls back to the command line.
func TestAnAttachedSecretNeedsAnEnvDocker(t *testing.T) {
	ctx := context.Background()
	f := &fakeDocker{}
	dir, opts := testOpts(t, f)
	f.rules = attachRules(attachInspectLabels(t, ownerIn(t, dir), map[string]string{SecretEnvLabel: "TOKEN"}))
	c, err := Attach(ctx, "abc123", opts...)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = c.Exec(ctx, []string{"env"}, []string{"TOKEN=" + secretValue}, "", nil)
	if err == nil {
		t.Fatal("Exec carried a secret on a Docker that is not an EnvDocker")
	}
	if strings.Contains(err.Error(), secretValue) {
		t.Errorf("the error %q holds the value", err)
	}
	if got := f.callsWith("exec"); len(got) != 0 {
		t.Errorf("exec ran: %q", got)
	}
	// An Exec with no secret entry still runs.
	f.rules = append(f.rules, &rule{prefix: "exec -i", outs: []string{"ok\n"}})
	if _, _, _, err := c.Exec(ctx, []string{"true"}, nil, "", nil); err != nil {
		t.Errorf("Exec with no secret: %v", err)
	}
	c.Close(ctx)
}
