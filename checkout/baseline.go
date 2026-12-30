package checkout

// The baseline cache: per-place caches filled by commands the caller names, run
// by the maker over the pin in a container of their own, and never written again.
// A derived place's per-place caches are overlays over it. The design is
// docs/derive.md, "The baseline cache".

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

const (
	// baselinesDir is the directory under the state directory that holds the
	// baselines, one directory for each key, and the lock that lets one build run
	// at a time.
	baselinesDir = "baselines"
	// baselineStatusTarget is where a build's status directory is mounted: the
	// build's script writes the exit status of each command there.
	baselineStatusTarget = "/checkout/baseline"
	// defaultMaxPlanOutput is the build output kept when MaxPlanOutput is zero.
	defaultMaxPlanOutput = 64 << 20
	// defaultBaselineMaxAge is how long Sweep keeps a baseline no place names.
	defaultBaselineMaxAge = 24 * time.Hour
)

// baselineTimeout ends a build. It is a variable so a test can shorten it.
var baselineTimeout = 30 * time.Minute

// baselineResult is what a build recorded, in result.json.
type baselineResult struct {
	// Exits is the exit status of each command that ran, in order. A command after
	// a non-zero one did not run: NotRun counts them.
	Exits  []int `json:"exits"`
	NotRun int   `json:"not_run,omitempty"`
	// ExitsUnknown is whether the status file was not what the build's script
	// writes, so the statuses are not known. A command in the container can write it.
	ExitsUnknown bool `json:"exits_unknown,omitempty"`
	// Overflow is whether the output passed the bound, which ended the build.
	Overflow bool `json:"overflow,omitempty"`
	// TimedOut is whether the build's time ran out.
	TimedOut bool      `json:"timed_out,omitempty"`
	Started  time.Time `json:"started"`
	Millis   int64     `json:"millis"`
}

// baselineKeyInput is what a baseline's key is made of. Its fields are in the
// order they are encoded, and each command's environment is a list of NAME=value
// sorted by name, so the key is the same on every run.
type baselineKeyInput struct {
	Repos      []baselineKeyRepo    `json:"repos"`
	Image      string               `json:"image"`
	Runtime    string               `json:"runtime"`
	User       string               `json:"user"`
	Ecosystems []string             `json:"ecosystems"`
	Build      []baselineKeyCommand `json:"build"`
	// Path is the PATH the commands run with. It is in the key so a baseline built
	// before the commands ran with the image's PATH (and may have failed to find
	// its programs) is not taken for the one built now.
	Path string `json:"path"`
}

type baselineKeyRepo struct {
	Path string `json:"path"`
	Tree string `json:"tree"`
}

// baselineKeyCommand is a baseline command in canonical form.
type baselineKeyCommand struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir"`
	Env  []string `json:"env"`
}

// canonicalCommands is the baseline's commands in the form the key encodes.
func canonicalCommands(cmds []agentworkspace.PlanCommand) []baselineKeyCommand {
	out := make([]baselineKeyCommand, len(cmds))
	for i, c := range cmds {
		env := []string{}
		for _, name := range slices.Sorted(maps.Keys(c.Env)) {
			env = append(env, name+"="+c.Env[name])
		}
		out[i] = baselineKeyCommand{Argv: slices.Clone(c.Argv), Dir: c.Dir, Env: env}
	}
	return out
}

// baselineKey is the hex SHA-256 of the canonical encoding of in.
func baselineKey(in baselineKeyInput) string {
	data, err := json.Marshal(in)
	if err != nil {
		panic(err) // plain strings and slices
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// shellWord is s as one word of a POSIX shell.
func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// commandScript runs each command in order, in a subshell of its own, with its
// directory and its environment (through env, so no name or value is read as shell),
// writes the exit status of each to the status directory, and stops at the first
// non-zero one. Each word is quoted, so the commands are argument lists and no shell
// syntax in them is read. A directory that is not there is status 126. The
// commands run with path as their PATH, the one a run step has (the image's, or
// the maker's own); /bin/sh itself is found by the absolute name it is started by.
func commandScript(cmds []agentworkspace.PlanCommand, path string) string {
	var sb strings.Builder
	sb.WriteString("PATH=" + shellWord(path) + "; export PATH\n")
	for _, c := range cmds {
		sb.WriteString("(")
		if c.Dir != "" {
			sb.WriteString("cd " + shellWord(c.Dir) + " || exit 126; ")
		}
		sb.WriteString("exec")
		if len(c.Env) > 0 {
			sb.WriteString(" env")
			for _, name := range slices.Sorted(maps.Keys(c.Env)) {
				sb.WriteString(" " + shellWord(name+"="+c.Env[name]))
			}
		}
		for _, w := range c.Argv {
			sb.WriteString(" " + shellWord(w))
		}
		sb.WriteString(")\nrc=$?\necho $rc >> " + baselineStatusTarget + "/exit\n[ $rc -eq 0 ] || exit 0\n")
	}
	return sb.String()
}

// baselinePATH is the PATH a baseline's commands run with, as a run step has it:
// the last PATH the maker's environment (with the cache variables) names, else the
// PATH of the image src was made from.
func baselinePATH(src Manifest, env []string) string {
	path := ""
	named := false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path, named = v, true
		}
	}
	if named {
		return path
	}
	return src.imagePATH()
}

// baselineFor makes sure the baseline b names exists for the place src, building
// it when it does not, and returns its key, its directory and its result. pins is
// the directory the source's pin repositories were copied under. It
// holds neither a place's turn nor the state directory's lock; at most one build
// runs in a maker at a time. A source with a repository started from a resume
// branch has no baseline (ErrNoPin): the tree it would run is an agent's.
func (m *DockerMaker) baselineFor(ctx context.Context, src Manifest, pins, stateDir, lockDir string, b *agentworkspace.Baseline) (string, string, baselineResult, error) {
	in := baselineKeyInput{
		Image: src.ImageID, Runtime: string(src.Runtime), User: src.User,
		Ecosystems: slices.Sorted(slices.Values(src.Ecosystems)),
		Build:      canonicalCommands(b.Build),
		Path:       baselinePATH(src, m.o.Env),
	}
	if in.Ecosystems == nil {
		in.Ecosystems = []string{}
	}
	for _, rc := range src.Repos {
		if rc.PinFrom {
			return "", "", baselineResult{}, fmt.Errorf("%w: %s was resumed from a branch an agent wrote, so no baseline is built over it", agentworkspace.ErrNoPin, rc.Path)
		}
		tree, err := pinTree(ctx, m.o.Git, pinPathOf(pins, rc.Clone))
		if err != nil {
			return "", "", baselineResult{}, err
		}
		in.Repos = append(in.Repos, baselineKeyRepo{Path: rc.Path, Tree: tree})
	}
	slices.SortFunc(in.Repos, func(a, b baselineKeyRepo) int { return strings.Compare(a.Path, b.Path) })
	key := baselineKey(in)
	root := filepath.Join(stateDir, baselinesDir)
	dir := filepath.Join(root, key)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", "", baselineResult{}, err
	}
	// The baselines' lock is held from the read of done to the touch of used, so a
	// Sweep, which takes the same lock, cannot remove a baseline between a derive
	// finding it and the place's manifest naming it; one build at a time as well.
	lock, err := lockStateWait(ctx, root)
	if err != nil {
		return "", "", baselineResult{}, err
	}
	defer lock.Unlock()
	if res, ok := readBaseline(dir); ok {
		touchBaseline(dir)
		return key, dir, res, nil
	}
	res, err := m.buildBaseline(ctx, src, pins, stateDir, lockDir, dir, b)
	if err != nil {
		return "", "", baselineResult{}, err
	}
	touchBaseline(dir)
	return key, dir, res, nil
}

// touchBaseline records that the baseline in dir was just taken, by a derive or a
// run, in a file of the baseline's own directory that no container mounts: Sweep
// judges the age of a baseline by it.
func touchBaseline(dir string) {
	os.WriteFile(filepath.Join(dir, "used"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// readBaseline is the result of the baseline in dir, and whether it is done.
func readBaseline(dir string) (baselineResult, bool) {
	if _, err := os.Stat(filepath.Join(dir, "done")); err != nil {
		return baselineResult{}, false
	}
	var res baselineResult
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err != nil || json.Unmarshal(data, &res) != nil {
		return baselineResult{}, false
	}
	return res, true
}

// buildBaseline builds the baseline b in dir, which is empty or what an
// interrupted build left. The caller holds the baselines' lock. The pin's tree of
// each repository is checked out apart, with none of the person's configuration,
// and b's commands run in one container over it, with no network, the per-place
// caches as the baseline's directories and the shared caches as a place has them.
// A command that exits non-zero ends the commands but not the baseline.
func (m *DockerMaker) buildBaseline(ctx context.Context, src Manifest, pins, stateDir, lockDir, dir string, b *agentworkspace.Baseline) (res baselineResult, err error) {
	if err := m.removeBaseline(ctx, dir); err != nil {
		return res, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, err
	}
	keyLock, err := LockDir(dir)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, keyLock.Unlock()) }()
	started := time.Now()

	tree := filepath.Join(dir, "tree")
	status := filepath.Join(dir, "status")
	overlays := filepath.Join(dir, "overlays")
	for _, d := range []string{tree, status} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return res, err
		}
	}
	// The id is this build's own: another state directory may build the same key now,
	// and what removes this build must not reach that one.
	nonce, err := newPlaceID()
	if err != nil {
		return res, err
	}
	id := "baseline-" + filepath.Base(dir)[:12] + "-" + nonce
	if err := writeBuilding(dir, baselineBuild{ID: id, Image: src.ImageID}); err != nil {
		return res, err
	}
	defer func() {
		err = errors.Join(err, RemoveOverlays(context.WithoutCancel(ctx), m.o.Docker, id, id, src.ImageID, overlays))
		err = errors.Join(err, removeTree(tree))
		os.Remove(overlays)
	}()

	// The pin's tree of each repository, at the path a place has it, over a
	// location with the directories they lie in.
	var mounts []container.Mount
	location := filepath.Join(tree, "location")
	if err := os.MkdirAll(location, 0o700); err != nil {
		return res, err
	}
	inLocation := false
	for i, rc := range src.Repos {
		dest := filepath.Join(tree, "repo-"+strconv.Itoa(i))
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return res, err
		}
		if err := m.checkoutPin(ctx, pinPathOf(pins, rc.Clone), dest, filepath.Join(tree, "index-"+strconv.Itoa(i))); err != nil {
			return res, fmt.Errorf("checkout: baseline: check out %s: %w", rc.Path, err)
		}
		if rc.Path == src.Location {
			inLocation = true
		} else if rel, rerr := filepath.Rel(src.Location, rc.Path); rerr == nil && filepath.IsLocal(rel) {
			if err := os.MkdirAll(filepath.Join(location, rel), 0o700); err != nil {
				return res, err
			}
		}
		mounts = append(mounts, container.Mount{Source: dest, Target: rc.Path})
	}
	if !inLocation {
		mounts = append([]container.Mount{{Source: location, Target: src.Location}}, mounts...)
	}
	slices.SortStableFunc(mounts, mountsByDepth)
	mounts = append(mounts, container.Mount{Source: status, Target: baselineStatusTarget})

	// The caches, as a place has them: the shared ones over a fresh overlay that
	// goes with the build, the per-place ones the baseline's own directories.
	caches, err := m.placeCaches(ctx, src.Ecosystems, cachePlan{location: src.Location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return res, err
	}
	overlayNo := 0
	cm, err := m.makeCaches(ctx, cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: id, name: id, dir: dir, overlays: overlays, next: &overlayNo, mounts: mounts}, caches)
	if err != nil {
		return res, err
	}
	mounts = append(mounts, cm.mounts...)
	vars, err := m.cacheEnv(src.Ecosystems, caches, m.o.Env)
	if err != nil {
		return res, err
	}
	crt, crtName := containerRuntime(src.Runtime)
	cfg := container.Config{
		Image:       src.ImageID,
		Runtime:     crt,
		RuntimeName: crtName,
		User:        src.User,
		WorkDir:     src.Location,
		Env:         placeEnv(slices.Concat(m.o.Env, vars)),
		Mounts:      mounts,
		Tmpfs:       append(containerTmpfs(placeTmpfs()), cm.tmpfs...),
		Network:     container.Network{Mode: container.NetworkNone},
		Limits: container.Limits{
			CPUs:        src.Limits.CPUs,
			MemoryBytes: src.Limits.MemoryBytes,
			PIDs:        int64(src.Limits.PIDs),
		},
		Labels: map[string]string{checkoutLabel: id},
	}
	out, err := os.OpenFile(filepath.Join(dir, "build.out"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return res, err
	}
	bctx, cancel := context.WithTimeout(ctx, baselineTimeout)
	defer cancel()
	sink := &bundleSink{w: out, max: m.o.MaxPlanOutput, cancel: cancel}
	locked := &lockedWriter{w: sink}
	// One output file gets both outputs, so they are one pipe in the container.
	argv := container.JoinOutput([]string{"/bin/sh", "-c", commandScript(b.Build, baselinePATH(src, m.o.Env)), "sh"})
	_, rerr := container.RunStream(bctx, cfg, argv, nil, locked, locked,
		container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	out.Close()
	res.Overflow = sink.over
	res.TimedOut = bctx.Err() != nil && ctx.Err() == nil && !sink.over
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if rerr != nil && !sink.over && !res.TimedOut {
		return res, fmt.Errorf("checkout: baseline build: %w", rerr)
	}
	var known bool
	res.Exits, known = readExits(status, "exit")
	res.ExitsUnknown = !known
	if !res.ExitsUnknown {
		res.NotRun = max(0, len(b.Build)-len(res.Exits))
	}
	res.Started, res.Millis = started, time.Since(started).Milliseconds()
	data, err := json.Marshal(res)
	if err != nil {
		return res, err
	}
	if err := os.WriteFile(filepath.Join(dir, "result.json"), data, 0o600); err != nil {
		return res, err
	}
	// The status directory and the build's tree are not part of the baseline.
	if err := os.RemoveAll(status); err != nil {
		return res, err
	}
	return res, os.WriteFile(filepath.Join(dir, "done"), []byte("done\n"), 0o600)
}

// buildingFile is the file of a baseline's directory that names its build, written
// before the build makes anything in docker.
const buildingFile = "building.json"

// baselineBuild is what it takes to remove a build that was killed: the id its
// container and volumes are labelled with, and the image to empty its overlays with.
type baselineBuild struct {
	ID    string `json:"id"`
	Image string `json:"image"`
}

func writeBuilding(dir string, b baselineBuild) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, buildingFile), data, 0o600)
}

// removeBaseline removes the baseline in dir. A build that did not finish may have left
// its container running, its volumes, and overlay directories that are root's: they go
// first, and when one stays dir stays too, for a later call.
func (m *DockerMaker) removeBaseline(ctx context.Context, dir string) error {
	overlays := filepath.Join(dir, "overlays")
	if _, err := os.Stat(filepath.Join(dir, "done")); errors.Is(err, os.ErrNotExist) {
		var b baselineBuild
		data, err := os.ReadFile(filepath.Join(dir, buildingFile))
		switch {
		case err == nil && json.Unmarshal(data, &b) == nil && strings.HasPrefix(b.ID, "baseline-"+filepath.Base(dir)[:12]+"-"):
			if err := m.endLabelled(ctx, b.ID); err != nil {
				return err
			}
			if err := wipeOverlayDir(ctx, m.o.Docker, b.Image, overlays); err != nil {
				return err
			}
		default:
			// A build of an earlier version, one killed before it made anything, or a
			// record that names no build of this baseline, whose containers are not its. An
			// overlay's work directory is empty when nothing was mounted at the kill, and
			// then it goes without a container, though its mode cannot be changed.
			if err := os.RemoveAll(overlays); err != nil {
				return fmt.Errorf("checkout: remove %s, which a build that was killed left: %w", overlays, err)
			}
		}
	}
	return removeTree(dir)
}

// lockedWriter serialises writes, since a container's standard output and
// standard error may be copied by two goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// maxStatusFile is the most a status file may hold: a few characters for each
// command, and a file past it is not one a build's script wrote.
const maxStatusFile = 4 << 10

// readSmall reads the file name in dir, which a container may write, at most max
// bytes. It opens the file through an os.Root on dir, without following a link and
// without blocking, and takes a regular file alone: a FIFO, a device, a link or a
// directory is refused, and so is a file past max. ok is false for each of those;
// a file that is not there is ok with no bytes.
func readSmall(dir, name string, max int64) (data []byte, ok bool) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, false
	}
	data, err = io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(data)) > max {
		return nil, false
	}
	return data, true
}

// readExits is the exit statuses a build's script wrote to the file name in the
// status directory dir, one integer on each line. ok is false when the file is not
// what the script writes (not a regular file, too large, or a line that is not an
// integer): the statuses are then unknown. A file that is not there holds none.
func readExits(dir, name string) (exits []int, ok bool) {
	data, ok := readSmall(dir, name, maxStatusFile)
	if !ok {
		return nil, false
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" && len(data) == 0 {
			break
		}
		n, err := strconv.Atoi(line)
		if err != nil || n < -1 || n > 255 {
			return nil, false
		}
		exits = append(exits, n)
	}
	return exits, true
}

// checkoutPin writes the pin's start tree into dest with none of the person's
// configuration, from the pin repository, through a temporary index so the pin
// repository is not written. Symbolic links are written as the tree has them.
func (m *DockerMaker) checkoutPin(ctx context.Context, pin, dest, index string) error {
	plain := m.o.Git.NoPersonConfig()
	defer os.Remove(index)
	_, err := plain.RunWith(ctx, pin, []string{"GIT_DIR=" + pin, "GIT_WORK_TREE=" + dest, "GIT_INDEX_FILE=" + index},
		"read-tree", "--reset", "-u", pinRef)
	return err
}

// baselineNote names the commands of a build that exited non-zero, or "".
func baselineNote(res baselineResult) string {
	var bad []string
	for i, e := range res.Exits {
		if e != 0 {
			bad = append(bad, fmt.Sprintf("command %d exited %d", i+1, e))
		}
	}
	switch {
	case res.Overflow:
		bad = append(bad, "its output passed the bound")
	case res.TimedOut:
		bad = append(bad, "it timed out")
	}
	if res.ExitsUnknown {
		bad = append(bad, "its exit statuses are not known")
	}
	if res.NotRun > 0 && len(bad) > 0 {
		bad = append(bad, fmt.Sprintf("%d commands did not run", res.NotRun))
	}
	if len(bad) == 0 {
		return ""
	}
	return "the baseline build did not finish cleanly: " + strings.Join(bad, ", ") + "; what was built is kept"
}

// baselineGrace is how long after it was last taken a baseline is never swept.
const baselineGrace = time.Minute

// sweepBaselines removes the baselines nothing needs: one with no done file whose
// lock nobody holds (a build that was interrupted, whose container and volumes go
// too), and one with done that no
// manifest, of a place or a run, names and that was last taken longer ago than
// BaselineMaxAge.
func (m *DockerMaker) sweepBaselines(ctx context.Context, stateDir string) error {
	root := filepath.Join(stateDir, baselinesDir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// A build holds the baselines' lock, and so does a sweep: one at a time, and a
	// sweep that finds a build running leaves the baselines to the next.
	rootLock, err := LockDir(root)
	if errors.Is(err, ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer rootLock.Unlock()
	named := map[string]bool{}
	places, _ := os.ReadDir(stateDir)
	for _, p := range places {
		if !p.IsDir() || !placeIDPattern.MatchString(p.Name()) {
			continue
		}
		if mf, err := ReadManifest(filepath.Join(stateDir, p.Name())); err == nil && mf.BaselineKey != "" {
			named[mf.BaselineKey] = true
		}
	}
	age := m.o.BaselineMaxAge
	if age < 0 {
		age = 0
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		lock, err := LockDir(dir)
		if errors.Is(err, ErrLocked) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		remove := false
		if fi, serr := os.Stat(filepath.Join(dir, "done")); serr != nil {
			remove = true
		} else if !named[e.Name()] {
			// Its age is the time since it was last taken: the used file, else the build.
			last := fi.ModTime()
			if u, uerr := os.Stat(filepath.Join(dir, "used")); uerr == nil && u.ModTime().After(last) {
				last = u.ModTime()
			}
			// Whatever the age option, one taken in the last minute is on its way to
			// a manifest that will name it.
			remove = time.Since(last) >= max(age, baselineGrace)
		}
		errs = append(errs, lock.Unlock())
		if remove {
			errs = append(errs, m.removeBaseline(ctx, dir))
		}
	}
	return errors.Join(errs...)
}
