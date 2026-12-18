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

// stepSink is a step's output: it writes to the step's output file, counts the
// bytes, and past max ends the container running by cancelling it and refuses the
// write. A step's commands share one, so the bound is the step's.
type stepSink struct {
	mu     sync.Mutex
	w      io.Writer
	max, n int64
	over   bool
	cancel context.CancelFunc
}

func (s *stepSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over || s.n+int64(len(p)) > s.max {
		s.over = true
		if s.cancel != nil {
			s.cancel()
		}
		return 0, errTooLarge
	}
	n, err := s.w.Write(p)
	s.n += int64(n)
	return n, err
}

// setCancel names the cancel func of the command now running.
func (s *stepSink) setCancel(c context.CancelFunc) {
	s.mu.Lock()
	s.cancel = c
	s.mu.Unlock()
}

func (s *stepSink) overflowed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.over
}

// replaceOut is s with {out} replaced by the directory the containers see it at.
func replaceOut(s string) string { return strings.ReplaceAll(s, agentworkspace.PlanOut, outTarget) }

// replaceOutAll is each word of each command with {out} replaced.
func replaceOutAll(cmds [][]string) [][]string {
	out := make([][]string, len(cmds))
	for i, c := range cmds {
		out[i] = make([]string, len(c))
		for j, w := range c {
			out[i][j] = replaceOut(w)
		}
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
	defer m.registerRun(from, cancel)()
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
	return res, err
}

// newStep makes the configuration of the container number k of the run, and the
// directory its overlays and caches are made in. build is the build step: its tree
// is the clones themselves and its per-place caches lie over the baseline; a run
// command's tree is a private overlay of them and its per-place caches are empty.
// {out} is read-only unless it is the build step. The container has no network.
func (rp *runPlace) newStep(ctx context.Context, m *DockerMaker, k int, build bool, plan agentworkspace.Plan) (container.Config, string, error) {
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
	if build {
		status := filepath.Join(stepDir, "status")
		if err := os.MkdirAll(status, 0o700); err != nil {
			return container.Config{}, "", err
		}
		mounts = append(mounts, container.Mount{Source: status, Target: baselineStatusTarget})
	}
	caches, err := m.placeCaches(ctx, rp.src.Ecosystems, cachePlan{location: rp.src.Location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return container.Config{}, "", err
	}
	setup := cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: rp.id, name: name, dir: stepDir, overlays: overlays, next: &n, mounts: mounts}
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
	var planEnv []string
	for _, e := range plan.Env {
		planEnv = append(planEnv, replaceOut(e))
	}
	crt, crtName := containerRuntime(rp.src.Runtime)
	return container.Config{
		Image:       rp.src.ImageID,
		Runtime:     crt,
		RuntimeName: crtName,
		User:        rp.src.User,
		WorkDir:     filepath.Join(rp.src.Location, plan.Dir),
		Env:         placeEnv(slices.Concat(m.o.Env, vars, planEnv)),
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
	k := 0
	opts := []container.Option{container.WithDocker(m.o.Docker)}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return err
	}
	opts = append(opts, container.WithLockDir(lockDir))

	if len(plan.Build) == 0 {
		res.Unsplit = true
	} else {
		cfg, _, err := rp.newStep(ctx, m, k, true, plan)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(rp.keep, "build.out"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		sctx, scancel := context.WithCancel(tctx)
		sink := &stepSink{w: f, max: maxOut, cancel: scancel}
		res.Build.Ran, res.Build.Output = true, f.Name()
		_, rerr := container.RunStream(sctx, cfg, []string{"/bin/sh", "-c", commandScript(replaceOutAll(plan.Build)), "sh"}, nil, sink, sink, opts...)
		scancel()
		cerr := f.Close()
		res.Build.Bytes, res.Build.Overflow = sink.n, sink.overflowed()
		var known bool
		res.Build.Exit, known = readExits(filepath.Join(rp.dir, "step-0", "status"), "exit")
		res.Build.StatusUnknown = !known
		res.Build.TimedOut = timedOut()
		if rerr != nil && !res.Build.Overflow && !res.Build.TimedOut && ctx.Err() == nil {
			return errors.Join(fmt.Errorf("checkout: the build step: %w", rerr), cerr)
		}
		if err := errors.Join(cerr, ctx.Err(), rp.endStep(context.WithoutCancel(ctx), m, k)); err != nil {
			return err
		}
		k++
	}

	// The run step runs whatever the build exited with: a build that fails for one
	// package is the ordinary case, and the commands decide what to do with what
	// was built. It does not run when the time is gone.
	if timedOut() {
		res.Notes = append(res.Notes, "the plan's time was spent in the build step, so the run step did not run")
		return rp.keepOut(ctx, m, res, maxOut)
	}
	f, err := os.OpenFile(filepath.Join(rp.keep, "run.out"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	sink := &stepSink{w: f, max: maxOut}
	res.Run.Ran, res.Run.Output = true, f.Name()
	var runErr error
	for i, cmd := range replaceOutAll(plan.Run) {
		if timedOut() || sink.overflowed() {
			break
		}
		cfg, _, err := rp.newStep(ctx, m, k, false, plan)
		if err != nil {
			runErr = err
			break
		}
		fmt.Fprintf(f, "[agentworkspace: command %d: %s]\n", i+1, cmd[0])
		cctx, ccancel := context.WithCancel(tctx)
		sink.setCancel(ccancel)
		exit, rerr := container.RunStream(cctx, cfg, cmd, nil, sink, sink, opts...)
		ccancel()
		switch {
		case sink.overflowed() || timedOut():
			// The command was ended; its status is not one it chose.
		case rerr != nil && ctx.Err() == nil:
			runErr = fmt.Errorf("checkout: run command %d: %w", i+1, rerr)
		case rerr == nil:
			res.Run.Exit = append(res.Run.Exit, exit)
		}
		if eerr := rp.endStep(context.WithoutCancel(ctx), m, k); eerr != nil {
			runErr = errors.Join(runErr, eerr)
		}
		k++
		if runErr != nil {
			break
		}
	}
	cerr := f.Close()
	res.Run.Bytes, res.Run.Overflow, res.Run.TimedOut = sink.n, sink.overflowed(), timedOut()
	if err := errors.Join(runErr, cerr, ctx.Err()); err != nil {
		return err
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
