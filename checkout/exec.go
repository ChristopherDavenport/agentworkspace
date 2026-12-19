package checkout

// A harness reaches a made place over stdio: ExecArgv gives the docker command
// line that runs a command in the place's live container, as the place's user,
// with the environment and PATH an after-fetch step gets. The caller starts the
// process and owns it. The design is docs/checkout.md, Reaching a place.

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// ExecRequest is a command to run in a made place: its argv, the directory it
// starts in, the environment it adds, and whether its standard input is open.
type ExecRequest struct {
	// Argv is the command and its arguments. It is not empty.
	Argv []string
	// Dir is the directory the command starts in. "" is the place's workdir. A
	// relative Dir is taken from the workdir, and an absolute one is taken as it
	// is; either must lie inside the workdir's tree, or it is refused.
	Dir string
	// Env are NAME=value entries added to the place's environment. An entry may
	// not name a variable the place sets; one that does is refused. HUSKY is the
	// exception: an rw place with a husky directory sets HUSKY=0 by default, and
	// an entry here wins over it.
	Env []string
	// Interactive keeps the command's standard input open (docker exec -i). There
	// is no terminal either way.
	Interactive bool
}

// ExecArgv is the docker command line that runs req.Argv in the live container
// of the place id, as the place's user, in req.Dir, with the place's environment
// and the image's PATH as the after-fetch steps get them. It starts with
// "docker", so the caller runs it as it is.
//
// The argv names the host's docker, so a program keeps it in process and never
// offers it over a wire. The caller owns the process it starts: Return and
// Abandon end it with the container, and a process the caller starts is not
// ended by ExecArgv.
//
// The place's turn is held only while the manifest is read and the container is
// checked, so the argv returned is used after the call has released the place. It
// is refused for an unknown or invalid id, a place that has ended, is being
// returned or is not made, and a place whose container is not running.
func (m *DockerMaker) ExecArgv(ctx context.Context, id string, req ExecRequest) ([]string, error) {
	if !placeIDPattern.MatchString(id) {
		return nil, fmt.Errorf("checkout: place id %q is not twelve lowercase hex digits", id)
	}
	dir, err := m.placeDir(id)
	if err != nil {
		return nil, err
	}
	release, err := m.takeTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()

	m.mu.Lock()
	lp := m.live[id]
	m.mu.Unlock()
	if lp != nil && lp.ended {
		return nil, fmt.Errorf("checkout: place %s has ended", id)
	}
	mf, err := ReadManifest(dir)
	if err != nil {
		return nil, m.goneError(id, err)
	}
	switch {
	case mf.Ended || mf.Abandoning || mf.Abandoned:
		return nil, fmt.Errorf("checkout: place %s has ended", id)
	case mf.Returning:
		return nil, fmt.Errorf("checkout: place %s is being returned", id)
	case !mf.Made:
		return nil, fmt.Errorf("checkout: place %s is not made", id)
	case mf.ContainerID == "":
		return nil, fmt.Errorf("checkout: place %s has no container", id)
	}
	running, err := m.containerRunning(ctx, mf.ContainerID)
	if err != nil {
		return nil, err
	}
	if !running {
		return nil, fmt.Errorf("checkout: place %s has no running container, and Sweep recovers such a place", id)
	}

	// The place's environment is the one its container was made with, and the
	// PATH an after-fetch step runs with when the maker's environment sets none.
	cacheVars, err := m.cacheEnv(mf.Ecosystems, mf.Caches, m.o.Env)
	if err != nil {
		return nil, err
	}
	placed := placeEnv(slices.Concat(m.o.Env, cacheVars))
	if !envNamesPATH(m.o.Env) {
		placed = append(placed, "PATH="+mf.imagePATH())
	}
	names := map[string]bool{}
	for _, kv := range placed {
		name, _, _ := strings.Cut(kv, "=")
		names[name] = true
	}
	for _, kv := range req.Env {
		if name, _, _ := strings.Cut(kv, "="); names[name] {
			return nil, fmt.Errorf("checkout: the command's environment sets %s, which the place's environment sets", name)
		}
	}
	// HUSKY=0 is a default, not one of the names a command may not set: a
	// command that sets HUSKY wins.
	if !envNames(req.Env, "HUSKY") {
		placed = huskyEnv(placed, mf.RW)
	}

	// The directory is the place's workdir, or a directory inside its tree.
	workdir := filepath.Join(mf.Location, mf.Workdir)
	d := req.Dir
	switch {
	case d == "":
		d = workdir
	case filepath.IsAbs(d):
		d = filepath.Clean(d)
	default:
		d = filepath.Join(workdir, d)
	}
	if rel, rerr := filepath.Rel(workdir, d); rerr != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("checkout: the command's directory %q is outside the place's workdir %s", req.Dir, workdir)
	}

	// The command line is container's, named by the container's id: a name the
	// docker host has since given another container is not reached.
	cfg := container.Config{Name: mf.ContainerID, User: mf.User}
	return cfg.ExecArgvStdin(req.Argv, append(placed, req.Env...), d, req.Interactive)
}
