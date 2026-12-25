package checkout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
)

var stepVolume = regexp.MustCompile(`-s[0-9]+-ov-`)

// volumeCount is the number of volumes of a run's containers the fake docker
// holds. (The fake ignores a label filter, so a run's cleanup also takes the
// source's volume from it; real docker lists the run's alone.)
func volumeCount(f *deriveFixture) int {
	f.docker.mu.Lock()
	defer f.docker.mu.Unlock()
	n := 0
	for _, v := range f.docker.volumes {
		if stepVolume.MatchString(v) {
			n++
		}
	}
	return n
}

var splitPlan = agentworkspace.Plan{
	Build: []agentworkspace.PlanCommand{cmd("go", "test", "-c", "-o", "{out}/bin", "./...")},
	Run: []agentworkspace.PlanCommand{
		{Argv: []string{"{out}/bin"}, Dir: "svc", Env: map[string]string{"OUT": "{out}/x", "A": "b"}},
		cmd("echo", "two"),
	},
}

// buildBoxes are the docker commands that started a build step's container.
func buildBoxes(f *deriveFixture) []string { return f.docker.find("-s0 --label") }

// execs and runs split the commands a fake docker played into the build step's
// execs and the run commands' one-shot containers.
func execs(f *deriveFixture) (execs, runs []string) {
	for _, s := range f.ld.steps {
		if strings.HasPrefix(s, "exec ") {
			execs = append(execs, s)
		} else {
			runs = append(runs, s)
		}
	}
	return
}

func TestRunContainersHaveNoNetworkAndTheMountsTheNoteGives(t *testing.T) {
	f := newPlanFixture(t)
	res, err := f.m.Run(context.Background(), f.srcID, splitPlan)
	if err != nil {
		t.Fatal(err)
	}
	boxes := buildBoxes(f.deriveFixture)
	exec, runs := execs(f.deriveFixture)
	if len(boxes) != 1 || len(exec) != 1 || len(runs) != 2 {
		t.Fatalf("containers: %d build containers, %d build commands, %d run commands, want 1, 1 and 2", len(boxes), len(exec), len(runs))
	}
	a := f.repo(t, "a")
	build := boxes[0]
	for _, want := range []string{"--network none", "--cpus 2", "--memory 1073741824", "--pids-limit 256", "dst=" + outTarget, "dst=" + a.Path} {
		if !strings.Contains(build, want) {
			t.Errorf("the build container lacks %q: %s", want, build)
		}
	}
	if strings.Contains(build, "dst="+outTarget+",readonly") {
		t.Error("{out} is read-only in the build step")
	}
	if strings.Contains(build, "type=volume,src=agentworkspace-checkout-") && strings.Contains(build, "-ov-") {
		// The shared caches are overlays; the tree is not: it is the clones themselves.
		if i := strings.Index(build, "dst="+a.Path); i > 0 && strings.Contains(build[max(0, i-140):i], "-ov-") {
			t.Errorf("the build's tree is an overlay: %s", build)
		}
	}
	for i, step := range runs {
		if !strings.Contains(step, "--network none") {
			t.Errorf("run command %d has a network: %s", i+1, step)
		}
		if !strings.Contains(step, "dst="+outTarget+",readonly") {
			t.Errorf("run command %d does not hold {out} read-only: %s", i+1, step)
		}
		if !strings.Contains(step, "dst="+a.Path) || !strings.Contains(step, "type=volume,src=agentworkspace-checkout-") {
			t.Errorf("run command %d has no private overlay of the tree: %s", i+1, step)
		}
		if !strings.Contains(step, "--cpus 2") {
			t.Errorf("run command %d does not carry the place's limits: %s", i+1, step)
		}
	}
	// A command's own directory and environment, with {out} replaced.
	if want := "-w " + filepath.Join(mustManifest(t, f.srcDir).Location, "svc") + " "; !strings.Contains(runs[0], want) {
		t.Errorf("the first run command lacks %q: %s", want, runs[0])
	}
	// Each command's one output file gets both outputs, so they are joined in the
	// container, in the build step and the run step alike.
	const join = ` -c exec "$@" 2>&1 sh `
	for _, want := range []string{"-e OUT=" + outTarget + "/x", "-e A=b", "--entrypoint /bin/sh ", join + outTarget + "/bin"} {
		if !strings.Contains(runs[0], want) {
			t.Errorf("the first run command lacks %q: %s", want, runs[0])
		}
	}
	if !strings.Contains(exec[0], " /bin/sh"+join+"go test -c -o "+outTarget+"/bin") {
		t.Errorf("the build command is %q, want it joined and {out} replaced", exec[0])
	}
	made := 0
	for _, c := range f.docker.find("volume create") {
		if stepVolume.MatchString(c) {
			made++
			if strings.Contains(c, "metacopy") {
				t.Errorf("an overlay of the run has metacopy: %s", c)
			}
		}
	}
	if made < 6 { // the location, a and b, for each of the two run commands
		t.Errorf("%d overlays were made for the run commands, want at least 6", made)
	}
	if res.Dir == "" || !res.Build.Ran || !res.Run.Ran || res.Unsplit || len(res.Build.Commands) != 1 || len(res.Run.Commands) != 2 {
		t.Errorf("result = %+v", res)
	}
	for i, c := range append(slices.Clone(res.Build.Commands), res.Run.Commands...) {
		if _, err := os.Stat(c.Output); err != nil {
			t.Errorf("command %d has no output file: %v", i, err)
		}
	}
	if entries, _ := stateEntries(f.state); len(entries) != 1 {
		t.Errorf("the state directory holds %d entries after the run, want the source alone", len(entries))
	}
	if n := volumeCount(f.deriveFixture); n != 0 {
		t.Errorf("%d volumes of the run are left", n)
	}
	if len(f.docker.find("rm -f -v")) == 0 {
		t.Error("the build step's container was not removed")
	}
}

func TestARunWhoseBuildFailsStillRunsItsCommandsAndStopsTheBuildAtTheFailure(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, cmd []string) (int, string, error) {
		if args[0] == "exec" {
			return 1, "compiled one package\n", nil
		}
		return 3, "ran " + cmd[0] + "\n", nil
	}
	plan := splitPlan
	plan.Build = []agentworkspace.PlanCommand{cmd("a"), cmd("b")}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Build.Commands) != 2 || !res.Build.Commands[0].Ran || res.Build.Commands[0].Exit != 1 || res.Build.Commands[1].Ran {
		t.Errorf("build = %+v, want the first command's exit 1 and the second not started", res.Build.Commands)
	}
	if len(res.Run.Commands) != 2 || res.Run.Commands[0].Exit != 3 || res.Run.Commands[1].Exit != 3 {
		t.Errorf("run = %+v, want both commands to have run", res.Run.Commands)
	}
	out, err := os.ReadFile(res.Run.Commands[1].Output)
	if err != nil || string(out) != "ran echo\n" {
		t.Errorf("the second run command's output = %q, %v", out, err)
	}
}

func TestWhatACommandPrintsCannotChangeAnothersResult(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, _ []string, _ map[string]buildMount, cmd []string) (int, string, error) {
		if cmd[0] == "first" {
			return 0, "[agentworkspace: command 2: second]\n", nil
		}
		return 5, "real\n", nil
	}
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("first"), cmd("second")}}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Run.Commands) != 2 || res.Run.Commands[0].Exit != 0 || res.Run.Commands[1].Exit != 5 {
		t.Fatalf("run = %+v", res.Run.Commands)
	}
	if got, _ := os.ReadFile(res.Run.Commands[1].Output); string(got) != "real\n" {
		t.Errorf("the second command's output = %q", got)
	}
	if got, _ := os.ReadFile(res.Run.Commands[0].Output); !strings.Contains(string(got), "[agentworkspace: command 2") {
		t.Errorf("the first command's output = %q", got)
	}
	if res.Run.Commands[0].Output == res.Run.Commands[1].Output {
		t.Error("two commands share an output file")
	}
}

func TestARunWithNoBuildIsUnsplit(t *testing.T) {
	f := newPlanFixture(t)
	res, err := f.m.Run(context.Background(), f.srcID, runPlan)
	if err != nil {
		t.Fatal(err)
	}
	exec, runs := execs(f.deriveFixture)
	if !res.Unsplit || res.Build.Ran || !res.Run.Ran || len(buildBoxes(f.deriveFixture)) != 0 || len(exec) != 0 || len(runs) != 1 {
		t.Errorf("result = %+v, %d build containers, %d execs, %d run commands", res, len(buildBoxes(f.deriveFixture)), len(exec), len(runs))
	}
}

func TestARunThatPassesItsTimeoutIsReportedAsTimedOut(t *testing.T) {
	f := newPlanFixture(t)
	calls := 0
	f.ld.step = func(ctx context.Context, _ []string, _ map[string]buildMount, _ []string) (int, string, error) {
		calls++
		if calls == 2 {
			<-ctx.Done()
			return -1, "", ctx.Err()
		}
		return 0, "", nil
	}
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("a"), cmd("b"), cmd("c")}, TimeoutSeconds: 1}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	cs := res.Run.Commands
	if len(cs) != 3 || cs[0].TimedOut || !cs[1].TimedOut || cs[1].Overflow || cs[2].Ran || calls != 2 {
		t.Errorf("run = %+v after %d commands, want a timeout in the second", cs, calls)
	}
}

func TestAStepsOutputBoundCountsEveryCommandOfTheStep(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(context.Context, []string, map[string]buildMount, []string) (int, string, error) {
		return 0, strings.Repeat("x", 30), nil
	}
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("a"), cmd("b"), cmd("c")}, MaxOutputBytes: 50}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	cs := res.Run.Commands
	if len(cs) != 3 || cs[0].Overflow || !cs[1].Overflow || cs[1].TimedOut || cs[2].Ran {
		t.Fatalf("run = %+v, want the second command to pass the step's bound and the third not to start", cs)
	}
	if got := cs[0].Bytes + cs[1].Bytes; got > 50 {
		t.Errorf("the commands kept %d bytes, over the step's 50", got)
	}
	if fi, err := os.Stat(cs[1].Output); err != nil || fi.Size() != cs[1].Bytes {
		t.Errorf("the second command's file is %v, %v", fi, err)
	}
}

func TestARunKeepsTheRegularFilesOfOutWithinTheBound(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, args []string, mounts map[string]buildMount, _ []string) (int, string, error) {
		if args[0] != "exec" {
			return 0, "", nil
		}
		out := mounts[outTarget].src
		os.MkdirAll(filepath.Join(out, "reports"), 0o700)
		os.WriteFile(filepath.Join(out, "reports", "r.xml"), []byte("<ok/>"), 0o600)
		os.WriteFile(filepath.Join(out, "big"), []byte(strings.Repeat("y", 500)), 0o600)
		os.Symlink("/etc/passwd", filepath.Join(out, "link"))
		return 0, "", nil
	}
	plan := agentworkspace.Plan{Build: []agentworkspace.PlanCommand{cmd("x")}, Run: []agentworkspace.PlanCommand{cmd("true")}, MaxOutputBytes: 100}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(res.Dir, "out", "reports", "r.xml")); err != nil || string(got) != "<ok/>" {
		t.Errorf("kept report = %q, %v", got, err)
	}
	for _, name := range []string{"big", "link"} {
		if _, err := os.Lstat(filepath.Join(res.Dir, "out", name)); err == nil {
			t.Errorf("out/%s was kept", name)
		}
	}
	notes := strings.Join(res.Notes, "\n")
	if !strings.Contains(notes, "out/big") || !strings.Contains(notes, "out/link") {
		t.Errorf("notes = %q, want the two files left behind named", res.Notes)
	}
}

func TestARunCleansUpAfterAFailureInEachStep(t *testing.T) {
	for name, fail := range map[string]func(f *deriveFixture){
		"build": func(f *deriveFixture) {
			f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, _ []string) (int, string, error) {
				if args[0] == "exec" {
					return -1, "", errors.New("docker failed")
				}
				return 0, "", nil
			}
		},
		"second run command": func(f *deriveFixture) {
			n := 0
			f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, _ []string) (int, string, error) {
				if args[0] == "exec" {
					return 0, "", nil
				}
				if n++; n == 2 {
					return -1, "", errors.New("docker failed")
				}
				return 0, "", nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlanFixture(t)
			fail(f.deriveFixture)
			if _, err := f.m.Run(context.Background(), f.srcID, splitPlan); err == nil {
				t.Fatal("a failing container gave a result")
			}
			if entries, _ := stateEntries(f.state); len(entries) != 1 {
				t.Errorf("the state directory holds %d entries, want the source alone", len(entries))
			}
			if n := volumeCount(f.deriveFixture); n != 0 {
				t.Errorf("%d volumes of the run are left", n)
			}
			if len(f.docker.find("rm -f -v")) == 0 && name == "build" {
				t.Error("the build step's container was not removed")
			}
			// The place's turn was given back: another run goes.
			f.ld.step = nil
			if _, err := f.m.Run(context.Background(), f.srcID, splitPlan); err != nil {
				t.Errorf("the next run: %v", err)
			}
		})
	}
}

func TestTwoRunsOnOnePlaceGoOneAtATime(t *testing.T) {
	f := newPlanFixture(t)
	var inflight, most atomic.Int32
	f.ld.step = func(context.Context, []string, map[string]buildMount, []string) (int, string, error) {
		n := inflight.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inflight.Add(-1)
		return 0, "", nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.m.Run(context.Background(), f.srcID, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("a"), cmd("b")}})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if most.Load() != 1 {
		t.Errorf("%d containers ran at once, want one at a time", most.Load())
	}
	if got := mustManifest(t, f.srcDir).Runs; got != 2 {
		t.Errorf("runs counted = %d, want 2", got)
	}
}

func TestSweepRemovesARunNobodyHolds(t *testing.T) {
	ctx := context.Background()
	f := newPlanFixture(t)
	rp, err := f.m.prepareRun(ctx, f.srcID, runPlan)
	if err != nil {
		t.Fatal(err)
	}
	// A run that died: its lock and turn are let go, its directory stays.
	rp.lock.Unlock()
	rp.lock = nil
	rp.serial()
	rp.serial = nil
	if _, err := f.m.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rp.dir); err == nil {
		t.Error("a run's directory that nobody holds survived the sweep")
	}
}

func TestEndingThePlaceRemovesItsRuns(t *testing.T) {
	f := newPlanFixture(t)
	if _, err := f.m.Run(context.Background(), f.srcID, runPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.srcDir, runsDir, "1")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Abandon(context.Background(), f.srcID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.srcDir, runsDir)); err == nil {
		t.Error("the place's runs outlived it")
	}
}

// TestEndingThePlaceCancelsItsRunAndNothingMakesItsDirectoryAgain: a run is in a
// step when the place is abandoned. The run is cancelled, the abandon waits for it
// and takes its turn after, and nothing the run does afterwards makes the place's
// directory or its output again.
func TestEndingThePlaceCancelsItsRunAndNothingMakesItsDirectoryAgain(t *testing.T) {
	f := newPlanFixture(t)
	entered := make(chan struct{})
	f.ld.step = func(ctx context.Context, _ []string, _ map[string]buildMount, _ []string) (int, string, error) {
		close(entered)
		<-ctx.Done()
		return -1, "", ctx.Err()
	}
	runDone := make(chan error, 1)
	go func() {
		_, err := f.m.Run(context.Background(), f.srcID, agentworkspace.Plan{Run: []agentworkspace.PlanCommand{cmd("wait")}})
		runDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(60 * time.Second):
		t.Fatal("the run never reached its step")
	}
	abandoned := make(chan error, 1)
	go func() { _, err := f.m.Abandon(context.Background(), f.srcID); abandoned <- err }()
	for _, c := range []chan error{runDone, abandoned} {
		select {
		case <-c:
		case <-time.After(60 * time.Second):
			t.Fatal("the run and the end of its place do not finish")
		}
	}
	if _, err := os.Stat(filepath.Join(f.srcDir, runsDir)); err == nil {
		t.Error("the place's runs directory is there after the place ended")
	}
	if entries, _ := stateEntries(f.state); len(entries) > 1 {
		for _, e := range entries {
			if e.Name() != filepath.Base(f.srcDir) {
				t.Errorf("a run's directory is left: %s", e.Name())
			}
		}
	}
}

func TestKeepingOutNeverMakesThePlacesDirectoryAgain(t *testing.T) {
	f := newPlanFixture(t)
	rp := f.prepare(t, runPlan)
	writeFile(t, filepath.Join(rp.dir, "out", "r.xml"), "<ok/>")
	// The place ends under the run.
	if err := os.RemoveAll(rp.srcDir); err != nil {
		t.Fatal(err)
	}
	var res agentworkspace.RunResult
	if err := rp.keepOut(context.Background(), f.m, &res, 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rp.srcDir); err == nil {
		t.Error("keeping the output made the place's directory again")
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "dropped because the place ended") {
		t.Errorf("notes = %q", res.Notes)
	}
}

func TestAPlanCommandsDirectoryIsRelativeToTheLocation(t *testing.T) {
	f := newPlanFixture(t)
	plan := agentworkspace.Plan{Run: []agentworkspace.PlanCommand{{Argv: []string{"x"}, Dir: "a/sub"}, cmd("y")}}
	if _, err := f.m.Run(context.Background(), f.srcID, plan); err != nil {
		t.Fatal(err)
	}
	loc := mustManifest(t, f.srcDir).Location
	_, runs := execs(f.deriveFixture)
	if !strings.Contains(runs[0], "-w "+filepath.Join(loc, "a", "sub")+" ") {
		t.Errorf("the first command's directory is not under the location: %s", runs[0])
	}
	if !strings.Contains(runs[1], "-w "+loc+" ") {
		t.Errorf("a command with no directory does not start in the location: %s", runs[1])
	}
}

// ending a build step: a command that ends the container leaves the commands after it
// with Ran unset and a note, and the real exit is told from a container that is gone.
func TestABuildCommandThatEndsTheContainerLeavesTheRestNotRun(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, cmd []string) (int, string, error) {
		if args[0] == "exec" && cmd[0] == "kill1" {
			// The command killed the container's first process: docker's exec fails
			// and the container is not running.
			f.ld.sweepDocker.mu.Lock()
			for _, b := range f.ld.sweepDocker.boxes {
				if stepName.MatchString(b.name) {
					b.running = false
				}
			}
			f.ld.sweepDocker.mu.Unlock()
			return -1, "", errors.New("container is not running")
		}
		return 0, "", nil
	}
	plan := agentworkspace.Plan{Build: []agentworkspace.PlanCommand{cmd("ok"), cmd("kill1"), cmd("never")}, Run: []agentworkspace.PlanCommand{cmd("r")}}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatalf("the run failed on a build container that ended: %v", err)
	}
	b := res.Build.Commands
	if len(b) != 3 || !b[0].Ran || !b[1].Ran || b[2].Ran {
		t.Fatalf("build = %+v, want the first two started and the third not", b)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "build container ended") {
		t.Errorf("notes = %q", res.Notes)
	}
	if !res.Run.Ran || len(res.Run.Commands) != 1 || !res.Run.Commands[0].Ran {
		t.Errorf("the run step did not go on: %+v", res.Run)
	}
}

func TestABuildFailureWithARunningContainerIsAnError(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, _ []string) (int, string, error) {
		if args[0] == "exec" {
			return -1, "", errors.New("docker failed")
		}
		return 0, "", nil
	}
	plan := agentworkspace.Plan{Build: []agentworkspace.PlanCommand{cmd("a")}, Run: []agentworkspace.PlanCommand{cmd("r")}}
	if _, err := f.m.Run(context.Background(), f.srcID, plan); err == nil {
		t.Fatal("a docker failure with the container running gave a result")
	}
}

func TestABuildCommandThatTimesOutLeavesTheRestAndTheRunStepUnrun(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(ctx context.Context, args []string, _ map[string]buildMount, cmd []string) (int, string, error) {
		if args[0] == "exec" && cmd[0] == "slow" {
			<-ctx.Done()
			return -1, "", ctx.Err()
		}
		return 0, "", nil
	}
	plan := agentworkspace.Plan{
		Build:          []agentworkspace.PlanCommand{cmd("fast"), cmd("slow"), cmd("never")},
		Run:            []agentworkspace.PlanCommand{cmd("r1"), cmd("r2")},
		TimeoutSeconds: 1,
	}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	b := res.Build.Commands
	if len(b) != 3 || !b[0].Ran || b[0].TimedOut || !b[1].TimedOut || b[2].Ran {
		t.Fatalf("build = %+v, want a timeout in the second and the third not run", b)
	}
	if res.Run.Ran || len(res.Run.Commands) != 2 || res.Run.Commands[0].Ran || res.Run.Commands[1].Ran {
		t.Errorf("run = %+v, want the run step not to run once the time is spent", res.Run)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "run step did not run") {
		t.Errorf("notes = %q", res.Notes)
	}
	if len(f.docker.find("rm -f -v")) == 0 {
		t.Error("the build step's container was not closed")
	}
	if len(f.ld.steps) == 0 {
		t.Fatal("no command ran")
	}
	if _, runs := execs(f.deriveFixture); len(runs) != 0 {
		t.Errorf("%d run commands ran after the time was spent", len(runs))
	}
}

func TestABuildCommandThatPassesTheStepsBoundEndsTheBuildButNotTheRun(t *testing.T) {
	f := newPlanFixture(t)
	f.ld.step = func(_ context.Context, args []string, _ map[string]buildMount, cmd []string) (int, string, error) {
		if args[0] == "exec" && cmd[0] == "noisy" {
			return 0, strings.Repeat("x", 100), nil
		}
		return 0, "ok", nil
	}
	plan := agentworkspace.Plan{
		Build:          []agentworkspace.PlanCommand{cmd("quiet"), cmd("noisy"), cmd("never")},
		Run:            []agentworkspace.PlanCommand{cmd("r1"), cmd("r2")},
		MaxOutputBytes: 40,
	}
	res, err := f.m.Run(context.Background(), f.srcID, plan)
	if err != nil {
		t.Fatal(err)
	}
	b := res.Build.Commands
	if len(b) != 3 || !b[0].Ran || b[0].Overflow || !b[1].Overflow || b[2].Ran {
		t.Fatalf("build = %+v, want an overflow in the second and the third not run", b)
	}
	if !res.Run.Ran || len(res.Run.Commands) != 2 || !res.Run.Commands[0].Ran || !res.Run.Commands[1].Ran {
		t.Errorf("run = %+v, want the run step to go on with a bound of its own", res.Run)
	}
	if len(f.docker.find("rm -f -v")) == 0 {
		t.Error("the build step's container was not closed")
	}
}

func TestARunOnAPlaceThatIsEndingIsRefusedAndTheMarkIsCleared(t *testing.T) {
	f := newPlanFixture(t)
	end := f.m.markEnding(f.srcID)
	_, err := f.m.Run(context.Background(), f.srcID, runPlan)
	if err == nil || !strings.Contains(err.Error(), "ending") {
		t.Fatalf("err = %v, want a refusal naming the ending place", err)
	}
	end()
	if _, err := f.m.Run(context.Background(), f.srcID, runPlan); err != nil {
		t.Errorf("after the end path cleared the mark: %v", err)
	}
	// A return that fails clears the mark too: a place that cannot be returned is not left refusing runs.
	f.m.markEnding(f.srcID)()
	if _, ok := f.m.ending[f.srcID]; ok {
		t.Error("the mark is still there")
	}
}

func TestARunPrunesTheKeptRunsBeyondTheBound(t *testing.T) {
	f := newPlanFixture(t)
	f.m.o.MaxKeptRuns = 2
	var last agentworkspace.RunResult
	for range 4 {
		var err error
		if last, err = f.m.Run(context.Background(), f.srcID, runPlan); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(f.srcDir, runsDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"3", "4"}) {
		t.Errorf("kept runs = %v, want the newest two, 3 and 4", names)
	}
	if filepath.Base(last.Dir) != "4" {
		t.Errorf("the last run's directory is %s", last.Dir)
	}
}
