package checkout

// The containers of a Run: the build step in one container, each run command in
// a container of its own over a private overlay of the built tree. The design is
// docs/derive.md, "Running a plan".

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// outTarget is where {out} is in a plan's containers: writable in the build step
// and read-only in the run step.
const outTarget = "/checkout/out"

// outBudget is a step's output bound, shared by the commands of the step.
type outBudget struct {
	mu     sync.Mutex
	max, n int64
}

// cmdSink is one command's output: it writes to the command's output file, counts
// its bytes against the step's budget, and once the budget is passed ends the
// command by cancelling it and refuses the write.
type cmdSink struct {
	b      *outBudget
	w      io.Writer
	n      int64
	over   bool
	cancel context.CancelFunc
}

func (s *cmdSink) Write(p []byte) (int, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.over || s.b.n+int64(len(p)) > s.b.max {
		s.over = true
		if s.cancel != nil {
			s.cancel()
		}
		return 0, errTooLarge
	}
	n, err := s.w.Write(p)
	s.b.n += int64(n)
	s.n += int64(n)
	return n, err
}

func (s *cmdSink) overflowed() bool {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.over
}

// replaceOut is s with {out} replaced by the directory the containers see it at.
func replaceOut(s string) string { return strings.ReplaceAll(s, agentworkspace.PlanOut, outTarget) }

// commandEnv is the environment entries a plan command adds, with {out} replaced in
// the values, in name order.
func commandEnv(c agentworkspace.PlanCommand) []string {
	var env []string
	for _, name := range slices.Sorted(maps.Keys(c.Env)) {
		env = append(env, name+"="+replaceOut(c.Env[name]))
	}
	return env
}

// commandArgv is the command's argument list with {out} replaced.
func commandArgv(c agentworkspace.PlanCommand) []string {
	out := make([]string, len(c.Argv))
	for i, w := range c.Argv {
		out[i] = replaceOut(w)
	}
	return out
}

// Run runs plan over a snapshot of the running place from, as docs/derive.md says:
// the place's tree is derived into a run directory, the paths the plan removes and
// restores are laid out, the build step runs in one container, and then each run
// command runs in a container of its own over a private overlay of the built tree.
// Every container has no network and the place's image, runtime, user and limits.
// The steps' output goes to files in the place's runs/<n>/ directory, with the
// regular files the plan left in {out}; Run parses none of it. Two runs on one
// place go one at a time, and a run holds no state lock while a container runs.
// Everything the run made is removed when it ends, also when it fails.
func (m *DockerMaker) Run(ctx context.Context, from string, plan agentworkspace.Plan) (res agentworkspace.RunResult, err error) {
	// Ending the place cancels this context (cancelRuns) and then waits for the run
	// turn, which this run holds until it has ended: the lock order is in runTurnKey.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	unregister, err := m.registerRun(from, cancel)
	if err != nil {
		return agentworkspace.RunResult{}, err
	}
	defer unregister()
	rp, err := m.prepareRun(rctx, from, plan)
	if err != nil {
		return agentworkspace.RunResult{}, err
	}
	defer func() {
		if derr := rp.discard(context.WithoutCancel(ctx), m); derr != nil {
			err = errors.Join(err, derr)
		}
	}()
	res = rp.res
	res.Dir = rp.keep
	err = rp.execute(rctx, m, plan, &res)
	if err == nil {
		m.pruneRuns(rp.srcDir, rp.n)
	}
	return res, err
}

// pruneRuns removes the oldest kept run directories of the place at srcDir beyond
// DockerOptions.MaxKeptRuns, counting back from run n, which has just kept its
// output. The removal goes through an os.Root on the place's directory, which is
// opened and not made: a place that has ended has nothing to prune.
func (m *DockerMaker) pruneRuns(srcDir string, n int) {
	root, err := os.OpenRoot(srcDir)
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), runsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		k, err := strconv.Atoi(e.Name())
		if err != nil || k > n-m.o.MaxKeptRuns {
			continue
		}
		root.RemoveAll(runsDir + "/" + e.Name())
	}
}

// newStep makes the configuration of the container number k of the run, and the
// directory its overlays and caches are made in. build is the build step: its tree
// is the clones themselves and its per-place caches lie over the baseline; a run
// command's tree is a private overlay of them and its per-place caches are empty.
// {out} is read-only unless it is the build step. The container has no network.
func (rp *runPlace) newStep(ctx context.Context, m *DockerMaker, k int, build bool) (container.Config, string, error) {
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return container.Config{}, "", err
	}
	stateDir := filepath.Dir(rp.dir)
	stepDir := filepath.Join(rp.dir, "step-"+strconv.Itoa(k))
	overlays := filepath.Join(stepDir, overlaysDir)
	if err := os.MkdirAll(stepDir, 0o700); err != nil {
		return container.Config{}, "", err
	}
	name := placePrefix + rp.id + "-s" + strconv.Itoa(k)
	n := 0
	var mounts []container.Mount
	tree := func(lower, target string) error {
		if build {
			mounts = append(mounts, container.Mount{Source: lower, Target: target})
			return nil
		}
		ov, err := makeOverlay(ctx, m.o.Docker, lockDir, rp.id, name, lower, overlays, n, false)
		if err != nil {
			return err
		}
		n++
		mounts = append(mounts, container.Mount{Source: ov.Volume, Target: target, Volume: true})
		return nil
	}
	loc, inLocation, err := rp.location()
	if err != nil {
		return container.Config{}, "", err
	}
	if !inLocation {
		if err := tree(loc, rp.src.Location); err != nil {
			return container.Config{}, "", err
		}
	}
	for _, rc := range rp.repos {
		if err := tree(rc.Clone, rc.Path); err != nil {
			return container.Config{}, "", err
		}
	}
	slices.SortStableFunc(mounts, mountsByDepth)
	out := filepath.Join(rp.dir, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		return container.Config{}, "", err
	}
	mounts = append(mounts, container.Mount{Source: out, Target: outTarget, ReadOnly: !build})
	for i, d := range rp.slots.Dirs() {
		mounts = append(mounts, container.Mount{Source: d, Target: ObjectsMount + "/" + strconv.Itoa(i), ReadOnly: true})
	}
	caches, err := m.placeCaches(ctx, rp.src.Ecosystems, cachePlan{location: rp.src.Location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return container.Config{}, "", err
	}
	setup := cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: rp.id, name: name, dir: stepDir, overlays: overlays, next: &n, mounts: mounts, fetched: filepath.Join(rp.dir, fetchedDir)}
	if build {
		setup.baseline = rp.baselineDir
	}
	cm, err := m.makeCaches(ctx, setup, caches)
	if err != nil {
		return container.Config{}, "", err
	}
	mounts = append(mounts, cm.mounts...)
	vars, err := m.cacheEnv(rp.src.Ecosystems, caches, m.o.Env)
	if err != nil {
		return container.Config{}, "", err
	}
	crt, crtName := containerRuntime(rp.src.Runtime)
	return container.Config{
		Image:       rp.src.ImageID,
		Runtime:     crt,
		RuntimeName: crtName,
		User:        rp.src.User,
		WorkDir:     rp.src.Location,
		Env:         placeEnv(slices.Concat(m.o.Env, vars)),
		Mounts:      mounts,
		Tmpfs:       append(containerTmpfs(placeTmpfs()), cm.tmpfs...),
		Network:     container.Network{Mode: container.NetworkNone},
		Limits: container.Limits{
			CPUs:        rp.plan.limits.CPUs,
			MemoryBytes: rp.plan.limits.MemoryBytes,
			PIDs:        int64(rp.plan.limits.PIDs),
		},
		Labels: map[string]string{checkoutLabel: rp.id},
	}, stepDir, nil
}

// location is the directory the run mounts at the place's location when no
// repository is the location itself, with the directories the repositories lie in
// made in it, and whether a repository is the location.
func (rp *runPlace) location() (string, bool, error) {
	loc := filepath.Join(rp.dir, "location")
	if err := os.MkdirAll(loc, 0o700); err != nil {
		return "", false, err
	}
	inLocation := false
	for _, rc := range rp.repos {
		rel := relTo(rp.src.Location, rc.Path)
		if rel == "." {
			inLocation = true
			continue
		}
		if err := os.MkdirAll(filepath.Join(loc, rel), 0o700); err != nil {
			return "", false, err
		}
	}
	return loc, inLocation, nil
}

// endStep removes what the step k's container made: its overlay volumes and the
// directory their uppers are in, then the step's directory.
func (rp *runPlace) endStep(ctx context.Context, m *DockerMaker, k int) error {
	stepDir := filepath.Join(rp.dir, "step-"+strconv.Itoa(k))
	name := placePrefix + rp.id + "-s" + strconv.Itoa(k)
	err := RemoveOverlays(ctx, m.o.Docker, rp.id, name, rp.src.ImageID, filepath.Join(stepDir, overlaysDir))
	if err != nil {
		return err
	}
	return removeTree(stepDir)
}

// padCommands is the results of a step's commands with one result for each of the
// n commands of the plan: the commands the step did not start have Ran unset.
func padCommands(cs []agentworkspace.CommandResult, n int) []agentworkspace.CommandResult {
	for len(cs) < n {
		cs = append(cs, agentworkspace.CommandResult{})
	}
	return cs
}

// openOutput makes the output file of command i of a step, in the run's output
// directory, which must be there.
func (rp *runPlace) openOutput(step string, i int) (*os.File, error) {
	return os.OpenFile(filepath.Join(rp.keep, step+"-"+strconv.Itoa(i+1)+".out"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
}

// execute runs the plan's steps over the laid-out tree and fills res.
func (rp *runPlace) execute(ctx context.Context, m *DockerMaker, plan agentworkspace.Plan, res *agentworkspace.RunResult) error {
	timeout := m.o.PlanTimeout
	if plan.TimeoutSeconds > 0 {
		timeout = time.Duration(plan.TimeoutSeconds) * time.Second
	}
	maxOut := m.o.MaxPlanOutput
	if plan.MaxOutputBytes > 0 {
		maxOut = plan.MaxOutputBytes
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timedOut := func() bool { return tctx.Err() != nil && ctx.Err() == nil }
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	opts := []container.Option{container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)}
	// finish records how one command ended, and reports whether the step goes on.
	finish := func(cr *agentworkspace.CommandResult, sink *cmdSink, exit int, rerr error, cmd int, stopOnFail bool) (bool, error) {
		cr.Ran = true
		cr.Bytes, cr.Overflow = sink.n, sink.overflowed()
		cr.TimedOut = !cr.Overflow && timedOut()
		switch {
		case cr.Overflow || cr.TimedOut:
			return false, nil
		case ctx.Err() != nil:
			return false, ctx.Err()
		case rerr != nil:
			return false, fmt.Errorf("checkout: command %d: %w", cmd, rerr)
		}
		cr.Exit = exit
		return !(stopOnFail && exit != 0), nil
	}

	k := 0
	if len(plan.Build) == 0 {
		res.Unsplit = true
	} else {
		res.Build.Ran = true
		cfg, _, err := rp.newStep(ctx, m, k, true)
		if err != nil {
			return err
		}
		cfg.Name = placePrefix + rp.id + "-s" + strconv.Itoa(k)
		c, err := container.New(tctx, cfg, opts...)
		if err != nil {
			return fmt.Errorf("checkout: the build step: %w", err)
		}
		budget := &outBudget{max: maxOut}
		var stepErr error
		for i, cmd := range plan.Build {
			if timedOut() {
				break
			}
			f, err := rp.openOutput("build", i)
			if err != nil {
				stepErr = err
				break
			}
			cctx, ccancel := context.WithCancel(tctx)
			sink := &cmdSink{b: budget, w: f, cancel: ccancel}
			dir := filepath.Join(rp.src.Location, cmd.Dir)
			// One output file gets both outputs, so they are one pipe in the
			// container (every place's image has /bin/sh: a make probes for it).
			argv := container.JoinOutput(commandArgv(cmd))
			exit, rerr := c.ExecStream(cctx, argv, commandEnv(cmd), dir, nil, sink, sink)
			ccancel()
			cr := agentworkspace.CommandResult{Output: f.Name()}
			ended := false
			if rerr != nil && ctx.Err() == nil && !sink.overflowed() && !timedOut() {
				// A failed exec is a command that ended the container (it killed the
				// first process) or a docker failure: the container tells which.
				if running, ierr := m.containerRunning(context.WithoutCancel(ctx), c.ID()); ierr == nil && !running {
					ended, rerr = true, nil
					exit = -1
				}
			}
			more, ferr := finish(&cr, sink, exit, rerr, i+1, true)
			res.Build.Commands = append(res.Build.Commands, cr)
			if cerr := f.Close(); cerr != nil && ferr == nil {
				ferr = cerr
			}
			if ended {
				res.Notes = append(res.Notes, fmt.Sprintf("the build container ended during build command %d, so the commands after it did not run", i+1))
				more = false
			}
			if ferr != nil || !more {
				stepErr = ferr
				break
			}
		}
		res.Build.Commands = padCommands(res.Build.Commands, len(plan.Build))
		stepErr = errors.Join(stepErr, c.Close(context.WithoutCancel(ctx)), rp.endStep(context.WithoutCancel(ctx), m, k))
		if stepErr != nil {
			return stepErr
		}
		k++
	}

	// The build step may have run project code: the person's files are put back
	// before anything of the run step, its services included, also when the build
	// failed. This is within the plan's time.
	spent := timedOut()
	if !res.Unsplit && !spent {
		changed, err := rp.layOutAgain(tctx, m)
		if spent = timedOut(); err != nil && !spent {
			return err
		}
		if n := len(changed); n > 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("the build step changed what the plan restores or removes: %d put back or removed again before the run step: %s",
				n, strings.Join(changed[:min(n, 5)], ", ")))
		}
	}
	// The run step runs whatever the build exited with: a build that fails for one
	// package is the ordinary case, and the commands decide what to do with what
	// was built. It does not run when the time is gone.
	if spent {
		res.Notes = append(res.Notes, "the plan's time was spent in the build step, so the run step did not run")
		res.Run.Commands = padCommands(nil, len(plan.Run))
		return rp.keepOut(ctx, m, res, maxOut)
	}
	var svcName string
	if rp.svc != nil {
		// A run has no place container to hold a lock, and may outlast the sweep's
		// orphan age: it holds the lock of its services' name until they are gone.
		lockDir, lerr := resolvedDir(m.o.LockDir)
		if lerr != nil {
			return lerr
		}
		unlockSvc, lerr := container.LockServices(runServicesName(rp), container.WithLockDir(lockDir))
		if lerr != nil {
			return fmt.Errorf("checkout: the run's services: %w", lerr)
		}
		defer unlockSvc() // runs after the close below: defers run last in, first out
		env, err := m.startRunServices(tctx, rp)
		if err != nil {
			return err
		}
		svcName = runServicesName(rp)
		// Whatever ends the run step, the services' state is read once, then they go.
		defer func() {
			cctx := context.WithoutCancel(ctx)
			if st, serr := env.Status(cctx); serr == nil {
				res.Services = st
			} else {
				res.Notes = append(res.Notes, fmt.Sprintf("the run's services' state could not be read: %v", serr))
			}
			if cerr := env.Close(cctx); cerr != nil {
				res.Notes = append(res.Notes, fmt.Sprintf("the run's services were not all removed: %v", cerr))
			}
		}()
	}
	res.Run.Ran = true
	defer func() { res.Run.Commands = padCommands(res.Run.Commands, len(plan.Run)) }()
	budget := &outBudget{max: maxOut}
	for i, cmd := range plan.Run {
		if timedOut() {
			break
		}
		cfg, _, err := rp.newStep(ctx, m, k, false)
		if err != nil {
			return err
		}
		cfg.WorkDir = filepath.Join(rp.src.Location, cmd.Dir)
		cfg.Env = append(cfg.Env, commandEnv(cmd)...)
		cfg.ServicesOf = svcName
		f, err := rp.openOutput("run", i)
		if err != nil {
			return errors.Join(err, rp.endStep(context.WithoutCancel(ctx), m, k))
		}
		cctx, ccancel := context.WithCancel(tctx)
		sink := &cmdSink{b: budget, w: f, cancel: ccancel}
		argv := container.JoinOutput(commandArgv(cmd))
		exit, rerr := container.RunStream(cctx, cfg, argv, nil, sink, sink, opts...)
		ccancel()
		cr := agentworkspace.CommandResult{Output: f.Name()}
		more, ferr := finish(&cr, sink, exit, rerr, i+1, false)
		res.Run.Commands = append(res.Run.Commands, cr)
		ferr = errors.Join(ferr, f.Close(), rp.endStep(context.WithoutCancel(ctx), m, k))
		k++
		if ferr != nil {
			return ferr
		}
		if !more {
			break
		}
	}
	return rp.keepOut(ctx, m, res, maxOut)
}

// keepOut copies the regular files the plan left in {out} into the run's output
// directory, through an os.Root on each side, within the output bound in all. A file
// that is not regular, or that would pass the bound, is named in the result's Notes
// and left behind.
func (rp *runPlace) keepOut(ctx context.Context, m *DockerMaker, res *agentworkspace.RunResult, bound int64) error {
	src, err := os.OpenRoot(filepath.Join(rp.dir, "out"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer src.Close()
	// The run's output directory is opened, not made: it is gone when the place has
	// ended, and nothing here may make the place's directory again.
	kroot, err := os.OpenRoot(rp.keep)
	if err != nil {
		res.Notes = append(res.Notes, "the output of {out} was dropped because the place ended")
		return nil
	}
	defer kroot.Close()
	if err := kroot.Mkdir("out", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	droot, err := kroot.OpenRoot("out")
	if err != nil {
		return err
	}
	defer droot.Close()
	var total int64
	return fs.WalkDir(src.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return err
		}
		if d.IsDir() {
			return droot.MkdirAll(p, 0o700)
		}
		fi, lerr := src.Lstat(p)
		switch {
		case lerr != nil:
			return lerr
		case !fi.Mode().IsRegular():
			res.Notes = append(res.Notes, fmt.Sprintf("out/%s is not a regular file, so it was not kept", p))
			return nil
		case total+fi.Size() > bound:
			res.Notes = append(res.Notes, fmt.Sprintf("out/%s would pass the %d bytes kept in all, so it was not kept", p, bound))
			return nil
		}
		in, err := src.OpenFile(p, os.O_RDONLY|syscallNonblock, 0)
		if err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("out/%s could not be opened, so it was not kept", p))
			return nil
		}
		defer in.Close()
		if st, serr := in.Stat(); serr != nil || !st.Mode().IsRegular() {
			res.Notes = append(res.Notes, fmt.Sprintf("out/%s is not a regular file, so it was not kept", p))
			return nil
		}
		if err := droot.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		out, err := droot.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		n, cerr := io.Copy(out, io.LimitReader(in, fi.Size()))
		total += n
		return errors.Join(cerr, out.Close())
	})
}
