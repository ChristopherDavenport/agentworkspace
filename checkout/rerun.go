package checkout

// A rerun packs a place whose container is gone, or whose processes a return
// could not stop. Each call of its pack runs as a fresh container of the place's
// image, over the place's own volumes and mounts, with no network and no sleep
// process: the pack needs nothing else. The design is docs/checkout.md, Return
// and Recovery.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// maxGitdir caps what is read of a worktree's gitdir file: its one line is a
// path, and a file the place wrote may be any size.
const maxGitdir = 4 << 10

// oneShot is the executor of a rerun. Each call runs in a fresh container made
// from cfg, which carries the place's image, mounts and limits, and is removed
// when the call ends. opts name the docker seam and the lock directory.
type oneShot struct {
	cfg  container.Config
	opts []container.Option
}

var _ placeExec = oneShot{}

// Exec runs argv in a fresh container, as container.Run does.
func (o oneShot) Exec(ctx context.Context, argv, env []string, dir string, stdin io.Reader) ([]byte, []byte, int, error) {
	return container.Run(ctx, o.run(env, dir), argv, stdin, o.opts...)
}

// ExecStream runs argv in a fresh container, as container.RunStream does.
func (o oneShot) ExecStream(ctx context.Context, argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return container.RunStream(ctx, o.run(env, dir), argv, stdin, stdout, stderr, o.opts...)
}

// run is the configuration of one call: the place's, with the call's added
// environment and directory.
func (o oneShot) run(env []string, dir string) container.Config {
	cfg := o.cfg
	cfg.Env = append(slices.Clone(cfg.Env), env...)
	if dir != "" {
		cfg.WorkDir = dir
	}
	return cfg
}

// oneShotOf is the executor of the place id, whose container is gone, as the
// manifest mf records it. Its mounts are the manifest's, in the order a make
// mounts them; a volume docker no longer holds is left out, since docker would
// make it empty in its place, and the worktrees it held are lost (lostWorktrees).
func (m *DockerMaker) oneShotOf(ctx context.Context, id string, mf *Manifest) (placeExec, []string, error) {
	if mf.ImageID == "" {
		return nil, nil, fmt.Errorf("checkout: place %s: the manifest names no image to run the pack in", id)
	}
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return nil, nil, err
	}
	live, err := m.liveVolumes(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("checkout: place %s: list its overlay volumes: %w", id, err)
	}
	var mounts []container.Mount
	var gone []string
	for _, mt := range mf.Mounts {
		switch {
		case mt.Kind != "volume":
			mounts = append(mounts, container.Mount{Source: mt.Source, Target: mt.Target, ReadOnly: mt.ReadOnly})
		case live[mt.Source]:
			mounts = append(mounts, container.Mount{Source: mt.Source, Target: mt.Target, Volume: true})
		default:
			gone = append(gone, mt.Target)
		}
	}
	slices.SortStableFunc(mounts, mountsByDepth)
	cfg := container.Config{
		Image:   mf.ImageID,
		Runtime: container.Runtime(mf.Runtime),
		User:    mf.User,
		WorkDir: mf.Location,
		Env:     placeEnv(m.o.Env),
		Mounts:  mounts,
		Tmpfs:   containerTmpfs(mf.Tmpfs),
		Network: container.Network{Mode: container.NetworkNone},
		Limits: container.Limits{
			CPUs:        mf.Limits.CPUs,
			MemoryBytes: mf.Limits.MemoryBytes,
			PIDs:        int64(mf.Limits.PIDs),
		},
		Labels: map[string]string{checkoutLabel: id},
	}
	ex := oneShot{cfg: cfg, opts: []container.Option{container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)}}
	return ex, lostWorktrees(mf, gone), nil
}

// liveVolumes is the set of the place id's overlay volumes that docker holds, by
// name.
func (m *DockerMaker) liveVolumes(ctx context.Context, id string) (map[string]bool, error) {
	out, err := runDocker(ctx, m.o.Docker, nil, "volume", "ls", "-q", "--filter", "label="+checkoutLabel+"="+id)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, v := range strings.Fields(string(out)) {
		live[v] = true
	}
	return live, nil
}

// mountsByDepth orders mounts by the depth of their targets, then by target, so
// a mount is made before whatever lies inside it.
func mountsByDepth(a, b container.Mount) int {
	if n := cmp.Compare(strings.Count(a.Target, "/"), strings.Count(b.Target, "/")); n != 0 {
		return n
	}
	return strings.Compare(a.Target, b.Target)
}

// lostWorktrees names the worktrees of the place's clones that a rerun cannot
// keep: those under /tmp, which a fresh container does not have, and those under
// the target of a volume that is gone (gone). The manifest does not list the
// worktrees, so they are read from each clone's .git/worktrees, where git keeps
// one directory per worktree whose gitdir file names the worktree's .git by its
// path in the place. Git is not run, and no link or special file is followed,
// since the place wrote them. The result is sorted and has no repeats.
func lostWorktrees(mf *Manifest, gone []string) []string {
	var lost []string
	for _, mr := range mf.Repos {
		if mr.Clone == "" {
			continue
		}
		for _, wt := range cloneWorktrees(mr.Clone) {
			if under(wt, "/tmp") || slices.ContainsFunc(gone, func(g string) bool { return under(wt, g) }) {
				lost = append(lost, wt)
			}
		}
	}
	slices.Sort(lost)
	return slices.Compact(lost)
}

// cloneWorktrees is the worktree directories, by their paths in the place, that
// the clone's .git/worktrees names. A gitdir file counts only when it is a regular
// file of plain directories, and its first line is a path ending in /.git.
func cloneWorktrees(clone string) []string {
	root := filepath.Join(clone, ".git", "worktrees")
	if !plainDir(filepath.Join(clone, ".git")) || !plainDir(root) {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var wts []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		file := filepath.Join(root, e.Name(), "gitdir")
		fi, err := os.Lstat(file)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		line, ok := gitdirLine(file)
		if !ok {
			continue
		}
		wts = append(wts, path.Dir(line))
	}
	return wts
}

// gitdirLine is the first line of the gitdir file at file, when it is a path
// ending in /.git. Only maxGitdir bytes are read.
func gitdirLine(file string) (string, bool) {
	f, err := os.Open(file)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, maxGitdir))
	if err != nil {
		return "", false
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(buf)), "\n")
	if !strings.HasPrefix(line, "/") || !strings.HasSuffix(line, "/.git") {
		return "", false
	}
	return line, true
}

// plainDir is whether p is a directory and not a link to one.
func plainDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// under is whether p is dir or lies under it.
func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}
