package checkout

// Make in rw mode. The place mounts the person's own repositories writable: the
// location at its own path, a git directory built on the host for each cloned
// repository mounted over its .git, a generated .git file over each linked
// worktree's and submodule's, and every repository it does not clone, other git
// entry, configured path and mount point of the plan read-only or as a mount
// point of its own. Nothing is cloned and nothing is overlaid. The design is
// docs/checkout.md, "rw mode". The plan is PlanRW; the git directories are BuildPlaceGitDir, AddPlaceWorktree and
// AddPlaceModule; the alternates are FinishForPlace's.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// rwModeName is the mode a manifest records for a place made in rw mode. A
// manifest with no mode is clone mode.
const rwModeName = string(agentworkspace.ModeRW)

// rwNotIsolated is the place statement's note on what rw gives up: the tree
// the place works in is the person's own, not a copy.
const rwNotIsolated = "rw: the person's tree is live and writable; not isolated"

// rwHuskyNote is Made.Notes' note on an rw place that holds husky: the hook
// files are read-only, but what they run from the tree is not.
const rwHuskyNote = "rw mode: husky's hook files are read-only, but husky 9 and later run them with node_modules/.bin, which this place can write, first on the PATH. " +
	"For git commands on your machine, set HUSKY=0 (--no-verify skips only some hooks), or use clone mode"

// The place's state directory holds, for an rw place, the git directory of
// each covered repository (gitdirs/<n>) and each generated .git file
// (gitfiles/<n>), numbered in the order they are built.
const (
	rwGitDirsDir  = "gitdirs"
	rwGitFilesDir = "gitfiles"
)

// huskyEnv is env, the environment of a place made from plan, with HUSKY=0
// added when the plan holds a husky directory and env does not set HUSKY:
// husky's installer, which npm install runs, writes into .husky/_ and would
// fail on a read-only .husky. plan is nil for a clone-mode place.
func huskyEnv(env []string, plan *RWPlan) []string {
	if plan == nil || len(plan.Husky) == 0 || envNames(env, "HUSKY") {
		return env
	}
	return append(env, "HUSKY=0")
}

// rwStart is what a cloned repository's HEAD named when the place was made:
// its commit, and the full ref of its branch, "" when detached.
type rwStart struct {
	head, branch string
	refs         map[string]string // every ref of the repository, with the object it names
}

// gitDirAlts is a git directory of the place and the host object directories it
// borrows, which FinishForPlace names by their slots.
type gitDirAlts struct {
	dst     string
	objects []string
}

// rwFile is a generated .git file of a plan: the entry, the cloned repository
// whose git directory it names (owner, relative to the location), and whether
// it names a submodule's git directory (module) or a linked worktree's, with
// that directory's name.
type rwFile struct {
	entry  GitEntry
	owner  string
	module bool
	name   string
}

// rwFileOwner says which repository a .git file of a plan belongs to, from the
// git directory its content names: <owner>/.git/worktrees/<name> for a linked
// worktree, <owner>/.git/modules/<name> for a submodule. A file naming any other
// directory, or one outside the location, is an error.
func rwFileOwner(e GitEntry, location string) (rwFile, error) {
	gitFile := filepath.Join(location, filepath.FromSlash(e.Path))
	target, err := gitFileTarget(e.Content, filepath.Dir(gitFile))
	if err != nil {
		return rwFile{}, fmt.Errorf("checkout: rw mode: the .git file %s: %w", e.Path, err)
	}
	// The owner's git directory is the first .git on the target's path. A
	// submodule is named by its path under modules/, so libs/sub is
	// .git/modules/libs/sub, and a linked worktree's is .git/worktrees/<name>.
	sep := string(filepath.Separator)
	cut := strings.Index(target, sep+".git"+sep)
	if cut < 0 {
		return rwFile{}, fmt.Errorf("checkout: rw mode: the .git file %s names %s, which is neither a linked worktree's nor a submodule's git directory", e.Path, target)
	}
	ownerGit := target[:cut+len(sep+".git")]
	inside, err := filepath.Rel(ownerGit, target)
	if err != nil {
		return rwFile{}, fmt.Errorf("checkout: rw mode: the .git file %s: %w", e.Path, err)
	}
	parts := strings.Split(filepath.ToSlash(inside), "/")
	var f rwFile
	switch {
	case len(parts) == 2 && parts[0] == "worktrees":
		f = rwFile{name: parts[1]}
	case len(parts) >= 2 && parts[0] == "modules":
		f = rwFile{module: true, name: strings.Join(parts[1:], "/")}
	default:
		return rwFile{}, fmt.Errorf("checkout: rw mode: the .git file %s names %s, which is neither a linked worktree's nor a submodule's git directory", e.Path, target)
	}
	rel, err := filepath.Rel(location, filepath.Dir(ownerGit))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return rwFile{}, fmt.Errorf("checkout: rw mode: the .git file %s names %s, outside the location", e.Path, target)
	}
	f.entry = e
	f.owner = cleanRel(filepath.ToSlash(rel))
	return f, nil
}

// readAlternates is the object directories a git directory's alternates file
// names, as buildGitDir wrote them: the host paths, before FinishForPlace.
func readAlternates(dst string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(dst, "objects", "info", "alternates"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// rwOverlap refuses a place over a location that overlaps the location of a place
// that is not ended, when either of the two is rw: one rw place per tree, and no
// place over a tree an rw place works in. Two clone-mode places may overlap, as
// they always could, unless one of them is persistent: a persistent place takes
// its tree alone. An ended place is not counted, since nothing of it is left in
// a tree. The places are read from the state directory, as Sweep lists them. A
// place whose Make wrote no manifest yet made nothing, and one whose manifest
// cannot be read is not counted: Sweep reports it failed and leaves it, and one
// unreadable file must not stop every Make. The overlap of such a place is not
// checked. A persistent place's message says whether its container runs: a running
// one is cleared by Return or Abandon, a stopped one by Sweep too.
func (m *DockerMaker) rwOverlap(ctx context.Context, stateDir, location string, rw, persistent bool) error {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return fmt.Errorf("checkout: read the state directory: %w", err)
	}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !placeIDPattern.MatchString(id) {
			continue
		}
		mf, err := ReadManifest(filepath.Join(stateDir, id))
		if err != nil {
			continue
		}
		other := mf.Mode == rwModeName
		if mf.Ended || !overlaps(location, mf.Location) || (!rw && !other && !persistent && !mf.Persistent) {
			continue
		}
		switch {
		case mf.Persistent:
			running := false
			if mf.ContainerID != "" {
				if running, err = m.containerRunning(ctx, mf.ContainerID); err != nil {
					return err
				}
			}
			if running {
				return fmt.Errorf("checkout: %s overlaps persistent place %s at %s; a persistent place takes its tree alone; Return or Abandon place %s to clear it", strconv.Quote(location), id, strconv.Quote(mf.Location), id)
			}
			return fmt.Errorf("checkout: %s overlaps persistent place %s at %s, whose container is stopped; a persistent place takes its tree alone; Return, Abandon or Sweep place %s to clear it", strconv.Quote(location), id, strconv.Quote(mf.Location), id)
		case other:
			return fmt.Errorf("checkout: %s overlaps rw place %s at %s; one rw place per tree; Return, Abandon or Sweep place %s to clear it", strconv.Quote(location), id, strconv.Quote(mf.Location), id)
		case rw:
			return fmt.Errorf("checkout: %s overlaps place %s at %s; an rw place takes its tree alone; Return, Abandon or Sweep place %s to clear it", strconv.Quote(location), id, strconv.Quote(mf.Location), id)
		}
		return fmt.Errorf("checkout: %s overlaps place %s at %s; a persistent place takes its tree alone; Return, Abandon or Sweep place %s to clear it", strconv.Quote(location), id, strconv.Quote(mf.Location), id)
	}
	return nil
}

// makeRW is Make in rw mode, after Make's request checks, its image digest and
// its location checks. The request takes no resume branch: the person's own
// checkout is the work. Everything the plan refuses is refused before anything is
// written, so a refused Make leaves no place. Then the manifest is written with
// the mode and the plan, the git directories and generated files are built for
// the place, each object directory takes its ObjectsMount slot and the
// alternates name the slots as the last host step, and the container is started
// with its mounts in parent-first order. A failed Make is unmade, as clone mode's
// is.
func (m *DockerMaker) makeRW(ctx context.Context, req agentworkspace.MakeRequest, location, stateDir, lockDir, imageID string, hosts map[string][]string, netw container.Network, state *Lock, svcPlan *servicePlan) (made agentworkspace.Made, err error) {
	if len(req.From) > 0 {
		return agentworkspace.Made{}, errors.New("checkout: rw mode takes no resume branch: the person's own checkout is the work; clone mode resumes a branch")
	}

	// The repositories clone mode would clone, those it would not, which the
	// plan holds whole, and the plan over them.
	tree, err := Walk(ctx, m.o.Git, location)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	var clones, held []string
	for _, r := range tree.Repos {
		if r.Unclonable == "" {
			clones = append(clones, cleanRel(r.Path))
		} else {
			held = append(held, cleanRel(r.Path))
		}
	}
	plan, err := PlanRW(ctx, m.o.Git, location, clones, held)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if len(plan.Refuse) > 0 {
		return agentworkspace.Made{}, fmt.Errorf("checkout: rw mode is refused for %s: %s; clone mode is the way", location, strings.Join(plan.Refuse, "; "))
	}
	// A repository with a git directory of its own is covered by one the place
	// builds. A .git file's owner must be one of them.
	var dirClones []string
	for _, c := range clones {
		if rwIsDir(filepath.Join(location, filepath.FromSlash(c), ".git")) {
			dirClones = append(dirClones, c)
		}
	}
	var files []rwFile
	for _, e := range plan.GitFiles {
		f, ferr := rwFileOwner(e, location)
		if ferr != nil {
			return agentworkspace.Made{}, ferr
		}
		if !slices.Contains(dirClones, f.owner) {
			return agentworkspace.Made{}, fmt.Errorf("checkout: rw mode is refused for %s: the .git file %s belongs to %s, which has no git directory of its own to cover; clone mode is the way", location, e.Path, f.owner)
		}
		files = append(files, f)
	}
	// On kata, a mount that would empty a host file is refused before anything is
	// written (rwkata.go).
	if err := rwKataCheck(location, plan, files, req.Runtime); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 1: the place's id, its directory and lock, and the manifest, written
	// before anything else is made.
	id, err := newPlaceID()
	if err != nil {
		return agentworkspace.Made{}, err
	}
	dir := filepath.Join(stateDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: place directory: %w", err)
	}
	lock, err := LockDir(dir)
	if err != nil {
		os.Remove(dir)
		return agentworkspace.Made{}, err
	}
	name := placePrefix + id
	st := &makeState{id: id, name: name, image: imageID, dir: dir, overlays: filepath.Join(dir, overlaysDir)}
	kept := false
	defer func() {
		if err != nil {
			made = agentworkspace.Made{}
			err = errors.Join(err, m.unmake(context.WithoutCancel(ctx), st))
		}
		if !kept {
			err = errors.Join(err, lock.Unlock())
		}
	}()
	imagePath, err := imagePATH(ctx, m.o.Docker, req.Image)
	if err != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the image %s: %w", req.Image, err)
	}
	tmpfs := placeTmpfs()
	startBare := rwStartBareLike(location, plan)
	if err = WriteManifest(dir, Manifest{
		ID:             id,
		Location:       location,
		Persistent:     req.Persistent,
		Mode:           rwModeName,
		ContainerName:  name,
		ImageID:        imageID,
		ImagePath:      imagePath,
		Runtime:        req.Runtime,
		User:           m.o.User,
		Limits:         req.Limits,
		Tmpfs:          tmpfs,
		Ecosystems:     slices.Clone(req.Ecosystems),
		FetchHosts:     hosts,
		Network:        placeNetworkRecord(netw),
		Services:       svcPlan.manifest(),
		RW:             &plan,
		StartBareLike:  startBare,
		StartBareState: rwStartBareState(location, startBare),
	}); err != nil {
		return agentworkspace.Made{}, err
	}
	// The state lock taken by Make is released now: the place's manifest names its
	// location and mode, so a later Make's overlap check sees it.
	if err = state.Unlock(); err != nil {
		return agentworkspace.Made{}, err
	}
	if err = os.MkdirAll(filepath.Join(dir, rwGitDirsDir), 0o700); err != nil {
		return agentworkspace.Made{}, err
	}
	if err = os.MkdirAll(filepath.Join(dir, rwGitFilesDir), 0o700); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 2: each cloned repository's start, and a git directory for each one
	// that has a .git directory. Each is pinned in its own repository, and each
	// clone's manifest entry is recorded before it is built, so a failure unpins it.
	pgs := map[string]PlaceGitDir{}
	starts := map[string]rwStart{}
	// gitDirs names each clone's own git directory in the state directory, and
	// objs is the git directory a clone's new objects go to, with the host object
	// directories it borrows (its start tree is taken into it, before the place).
	gitDirs := map[string]string{}
	objs := map[string]gitDirAlts{}
	var finish []gitDirAlts
	for _, c := range clones {
		abs := filepath.Join(location, filepath.FromSlash(c))
		st.cloned = append(st.cloned, abs)
		if err = UpdateManifest(dir, func(mf *Manifest) {
			mf.Repos = append(mf.Repos, ManifestRepo{Path: abs})
		}); err != nil {
			return agentworkspace.Made{}, err
		}
		var start rwStart
		if slices.Contains(dirClones, c) {
			dst := filepath.Join(dir, rwGitDirsDir, strconv.Itoa(len(pgs)))
			if err = os.Mkdir(dst, 0o700); err != nil {
				return agentworkspace.Made{}, err
			}
			pg, berr := BuildPlaceGitDir(ctx, m.o.Git, abs, dst, id)
			if berr != nil {
				return agentworkspace.Made{}, berr
			}
			pgs[c] = pg
			gitDirs[c] = filepath.ToSlash(filepath.Join(rwGitDirsDir, strconv.Itoa(len(pgs)-1)))
			objs[c] = gitDirAlts{dst: pg.Dir, objects: pg.Alternates}
			start.head = pg.Head
			if pg.Branch != "" {
				start.branch = "refs/heads/" + pg.Branch
			}
			finish = append(finish, gitDirAlts{dst: pg.Dir, objects: pg.Alternates})
		} else {
			branch, oid, herr := headOf(ctx, m.o.Git, abs)
			if herr != nil {
				return agentworkspace.Made{}, herr
			}
			start = rwStart{head: oid, branch: branch}
		}
		if start.refs, err = startRefsOf(ctx, m.o.Git, abs); err != nil {
			return agentworkspace.Made{}, err
		}
		stashes, err := startStashesOf(ctx, m.o.Git, abs)
		if err != nil {
			return agentworkspace.Made{}, err
		}
		starts[c] = start
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for k := range mf.Repos {
				if mf.Repos[k].Path == abs {
					mf.Repos[k].StartHead = start.head
					mf.Repos[k].StartBranch = start.branch
					mf.Repos[k].StartRefs = start.refs
					mf.Repos[k].StartStashes = stashes
					mf.Repos[k].GitDir = gitDirs[c]
					if gitDirs[c] != "" {
						mf.Repos[k].GitHead = gitDirs[c] + "/HEAD"
					}
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// Step 3: each generated .git file, from the git directory of the repository
	// that owns it: a linked worktree is added to the owner's git directory, a
	// submodule's git directory is built under the owner's modules/. Each
	// generated file is written to the state directory, and the submodule's
	// alternates are kept for the slots.
	gitFileState := map[string]string{} // a .git file's host path → its generated file
	for i, f := range files {
		owner := pgs[f.owner]
		gitFile := filepath.Join(location, filepath.FromSlash(f.entry.Path))
		var generated string
		if f.module {
			sub, rerr := filepath.Rel(filepath.Join(location, filepath.FromSlash(f.owner)), filepath.Dir(gitFile))
			if rerr != nil {
				return agentworkspace.Made{}, rerr
			}
			generated, err = AddPlaceModule(ctx, m.o.Git, owner, filepath.ToSlash(sub), f.name)
			if err != nil {
				return agentworkspace.Made{}, err
			}
			// A submodule held whole is not returned, so nothing would remove
			// its pin. Its own HEAD keeps what the place reads.
			if slices.Contains(held, path.Dir(f.entry.Path)) {
				if err = Unpin(ctx, m.o.Git, filepath.Dir(gitFile), id); err != nil {
					return agentworkspace.Made{}, err
				}
			}
			modDst := filepath.Join(owner.Dir, "modules", f.name)
			objects, aerr := readAlternates(modDst)
			if aerr != nil {
				return agentworkspace.Made{}, aerr
			}
			finish = append(finish, gitDirAlts{dst: modDst, objects: objects})
			objs[path.Dir(f.entry.Path)] = gitDirAlts{dst: modDst, objects: objects}
		} else {
			generated, err = AddPlaceWorktree(ctx, m.o.Git, owner, filepath.Dir(gitFile), f.name, f.entry.Content)
			if err != nil {
				return agentworkspace.Made{}, err
			}
			// A linked worktree's objects are its common directory's: the owner's.
			objs[path.Dir(f.entry.Path)] = gitDirAlts{dst: owner.Dir, objects: owner.Alternates}
		}
		state := filepath.Join(dir, rwGitFilesDir, strconv.Itoa(i))
		if err = os.WriteFile(state, []byte(generated), 0o600); err != nil {
			return agentworkspace.Made{}, err
		}
		gitFileState[gitFile] = state
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for k := range mf.Repos {
				if mf.Repos[k].Path == filepath.Dir(gitFile) {
					mf.Repos[k].GitFile = filepath.ToSlash(filepath.Join(rwGitFilesDir, strconv.Itoa(i)))
					mf.Repos[k].GitOwner = gitDirs[f.owner]
					// A submodule's git directory is under its owner's modules/, a
					// linked worktree's under its owner's worktrees/, both named f.name.
					if f.module {
						mf.Repos[k].GitHead = gitDirs[f.owner] + "/modules/" + f.name + "/HEAD"
					} else {
						mf.Repos[k].GitHead = gitDirs[f.owner] + "/worktrees/" + f.name + "/HEAD"
					}
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// Step 3b: each repository's start tree and the gitlinks its nested
	// repositories stand for, as clone mode records them. The return's commit step
	// reads the start tree: a worktree still at its start tree, with HEAD still at
	// its start head, is clean, so the person's own changes from before Make are
	// not reported as the session's work. The commit step never commits in rw mode
	// (CommitScript), so nothing is kept out of a commit by this; the changes stay
	// in the tree. It runs after the git files, so each clone's git directory
	// exists, and its new objects are written into that directory, never into the
	// person's object store.
	trees, err := rwStartTrees(ctx, m.o.Git, location, clones, starts, objs)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	for _, c := range clones {
		abs := filepath.Join(location, filepath.FromSlash(c))
		if err = UpdateManifest(dir, func(mf *Manifest) {
			for k := range mf.Repos {
				if mf.Repos[k].Path == abs {
					mf.Repos[k].StartTree = trees[c].tree
					mf.Repos[k].Gitlinks = trees[c].links
				}
			}
		}); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// Step 4: the object directories take their slots, and each git directory's
	// alternates name the slots. This is the last host step: host git does not run
	// over a git directory after it, since it names only paths the place sees.
	slots := &ObjectSlots{}
	for _, fa := range finish {
		for _, o := range fa.objects {
			slots.Slot(o)
		}
	}
	places := map[string]string{}
	for i, d := range slots.Dirs() {
		places[d] = ObjectsMount + "/" + strconv.Itoa(i)
	}
	for _, fa := range finish {
		if err = FinishForPlace(fa.dst, fa.objects, places); err != nil {
			return agentworkspace.Made{}, err
		}
	}

	// Step 5: the mounts. Each is checked as a bind source. They are sorted parent
	// first, so a mount is made before whatever lies inside it; the object
	// directories come last, at their slots, as clone mode mounts them.
	at := func(p string) string { return filepath.Join(location, filepath.FromSlash(p)) }
	binds := []container.Mount{{Source: location, Target: location}}
	for _, p := range plan.MountPoints {
		binds = append(binds, container.Mount{Source: at(p), Target: at(p)})
	}
	for _, c := range plan.Covered {
		pg, ok := pgs[path.Dir(c)]
		if !ok {
			return agentworkspace.Made{}, fmt.Errorf("checkout: rw mode: %s is covered but has no git directory built", c)
		}
		binds = append(binds, container.Mount{Source: pg.Dir, Target: at(c)})
	}
	for _, f := range files {
		gf := at(f.entry.Path)
		binds = append(binds, container.Mount{Source: gitFileState[gf], Target: gf, ReadOnly: true})
	}
	for _, p := range plan.ReadOnly {
		binds = append(binds, container.Mount{Source: at(p), Target: at(p), ReadOnly: true})
	}
	for _, b := range binds {
		if err = container.CheckSource(ctx, b.Source, lockDir); err != nil {
			return agentworkspace.Made{}, fmt.Errorf("checkout: %s: %w", b.Target, err)
		}
	}
	slices.SortStableFunc(binds, mountsByDepth)
	mounts := slices.Clone(binds)
	recs := make([]Mount, 0, len(mounts))
	for _, b := range mounts {
		recs = append(recs, Mount{Source: b.Source, Target: b.Target, ReadOnly: b.ReadOnly, Kind: "bind"})
	}
	for i, d := range slots.Dirs() {
		target := ObjectsMount + "/" + strconv.Itoa(i)
		mounts = append(mounts, container.Mount{Source: d, Target: target, ReadOnly: true})
		recs = append(recs, Mount{Source: d, Target: target, ReadOnly: true, Kind: "objects"})
	}
	var unclonable []string
	for _, r := range tree.Repos {
		if r.Unclonable != "" {
			unclonable = append(unclonable, filepath.Join(location, r.Path))
		}
	}
	// The caches are resolved, checked against the mounts and made, as clone mode
	// makes them. Their volumes and directories join the mounts here, but never
	// mf.Mounts. An rw place has no overlays of its own, so the caches' overlays are
	// checked here, and a cache falls back to a read-only bind when they fail.
	var caches []ManifestCache
	caches, err = m.placeCaches(ctx, req.Ecosystems, cachePlan{location: location, stateDir: stateDir, lockDir: lockDir, mounts: mounts})
	if err != nil {
		return agentworkspace.Made{}, err
	}
	st.caches = caches
	overlayNo := 0
	overlayErr := cacheOverlayErr(ctx, m.o.Docker, caches, filepath.Join(dir, overlaysDir))
	cm, err := m.makeCaches(ctx, cacheSetup{docker: m.o.Docker, lockDir: lockDir, id: id, name: name, dir: dir, overlays: filepath.Join(dir, overlaysDir), next: &overlayNo, hostErr: overlayErr, mounts: mounts}, caches)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	mounts = append(mounts, cm.mounts...)
	cacheVars, err := m.cacheEnv(req.Ecosystems, caches, m.o.Env)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	if err = UpdateManifest(dir, func(mf *Manifest) {
		mf.Mounts = append(mf.Mounts, recs...)
		mf.Ignored = tree.Ignored
		mf.Unclonable = unclonable
		mf.Caches = caches
	}); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 6: the container, with its mounts, labels and limits, as clone mode
	// makes it.
	labels := map[string]string{}
	maps.Copy(labels, req.Labels)
	labels[checkoutLabel] = id
	if m.o.Offering != "" {
		mounts = append(mounts, container.Mount{Source: m.o.Offering, Target: offeringPath, ReadOnly: true})
	}
	crt, crtName := containerRuntime(req.Runtime)
	placeServices, err := m.startServices(ctx, st, svcPlan, req.Runtime)
	if err != nil {
		return agentworkspace.Made{}, err
	}
	c, err := container.New(ctx, container.Config{
		ServiceNetwork: svcPlan != nil, ServiceNames: svcPlan.names(),
		Image:       req.Image,
		Runtime:     crt,
		RuntimeName: crtName,
		Name:        name,
		User:        m.o.User,
		WorkDir:     filepath.Join(location, req.Workdir),
		Env:         huskyEnv(placeEnv(slices.Concat(m.o.Env, cacheVars)), &plan),
		Mounts:      mounts,
		Tmpfs:       append(containerTmpfs(tmpfs), cm.tmpfs...),
		Network:     netw,
		Proxy:       m.placeProxy(netw),
		Limits: container.Limits{
			CPUs:        req.Limits.CPUs,
			MemoryBytes: req.Limits.MemoryBytes,
			PIDs:        int64(req.Limits.PIDs),
		},
		Labels: labels,
	}, container.WithDocker(m.o.Docker), container.WithLockDir(lockDir))
	if err != nil {
		return agentworkspace.Made{}, err
	}
	st.container = c
	madeContainer(c)
	desc := c.Descriptor()
	if desc.Ref != imageID {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the image %s changed while the place was made: its id was %s and the container runs %s", req.Image, imageID, desc.Ref)
	}
	if err = UpdateManifest(dir, func(mf *Manifest) { mf.ContainerID, mf.Workdir = c.ID(), req.Workdir }); err != nil {
		return agentworkspace.Made{}, err
	}

	// Step 7: the image needs sh, git and rm, and the place's sleep is recorded,
	// as clone mode records them.
	_, _, exit, xerr := c.Exec(ctx, []string{"/bin/sh", "-c", placePath + "command -v git && command -v sh && command -v rm"}, nil, "", nil)
	if xerr != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: check the image: %w", xerr)
	}
	if exit != 0 {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the image %s lacks git or sh, or rm, which a place needs", req.Image)
	}
	out, _, exit, xerr := c.Exec(ctx, []string{"/bin/sh", "-c", sleepScript}, nil, "", nil)
	if xerr != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: find the place's sleep: %w", xerr)
	}
	pids := strings.Fields(string(out))
	if exit != 0 || len(pids) != 1 {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the place has %d sleep processes under PID 1, want one (exit %d)", len(pids), exit)
	}
	pid, perr := strconv.Atoi(pids[0])
	if perr != nil {
		return agentworkspace.Made{}, fmt.Errorf("checkout: the place's sleep pid %q: %w", pids[0], perr)
	}
	if err = UpdateManifest(dir, func(mf *Manifest) { mf.SleepPID = pid }); err != nil {
		return agentworkspace.Made{}, err
	}
	// Step 8: what Make returns. Each clone's start is its HEAD as it was.
	repos := make([]agentworkspace.Repo, 0, len(tree.Repos))
	notes := append([]string{"rw mode: no overlays; the tree is live"}, cm.notes...)
	if len(plan.Husky) > 0 {
		notes = append(notes, rwHuskyNote)
	}
	for _, r := range tree.Repos {
		if r.Unclonable == "" {
			s := starts[cleanRel(r.Path)]
			r.Head = s.head
			r.Branch = strings.TrimPrefix(s.branch, "refs/heads/")
		} else {
			notes = append(notes, fmt.Sprintf("%s: %s; read-only from your machine, its .git included", relTo(location, filepath.Join(location, r.Path)), r.Unclonable))
		}
		repos = append(repos, r)
	}
	place := placeFiles(c.Config().Place(), mounts)
	place.Services = placeServices
	place.Notes = append(place.Notes, agentworkspace.Note{Source: agentworkspace.SourceMade, Text: rwNotIsolated})
	statement := agentworkspace.Made{
		ID:         id,
		Workdir:    req.Workdir,
		Descriptor: desc,
		Place:      place,
		Repos:      repos,
		DeepDirs:   tree.DeepDirs,
		FetchHosts: hosts,
		Notes:      notes,
		Persistent: req.Persistent,
	}
	// The place is made, and what Make returns is recorded with it (Recorded).
	if err = UpdateManifest(dir, func(mf *Manifest) { mf.Made, mf.Recorded = true, &statement }); err != nil {
		return agentworkspace.Made{}, err
	}
	m.keep(id, &livePlace{c: c, lock: lock})
	kept = true
	return statement, nil
}

// rwTree is a repository's start tree and the gitlinks it was taken with.
type rwTree struct {
	tree  string
	links map[string]string
}

// startRefsOf lists every ref of the repository at dir, with the object each
// names. Clone mode records the same list at Make: a return finds the refs that
// moved against it, so the person's other branches are not carried back.
func startRefsOf(ctx context.Context, g *Git, dir string) (map[string]string, error) {
	out, err := gitText(ctx, g, dir, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if name, target, ok := strings.Cut(line, " "); ok {
			refs[name] = target
		}
	}
	return refs, nil
}

// startStashesOf lists the commits of the stash list of the repository at dir,
// newest first, as its refs/stash reflog holds them. A repository with no stash
// has none.
func startStashesOf(ctx context.Context, g *Git, dir string) ([]string, error) {
	if _, err := g.Run(ctx, dir, "rev-parse", "--verify", "-q", "refs/stash"); err != nil {
		if exitStatus(err) == 1 {
			return nil, nil
		}
		return nil, err
	}
	out, err := gitText(ctx, g, dir, "reflog", "show", "--format=%H", "refs/stash")
	if err != nil {
		return nil, err
	}
	var oids []string
	for _, line := range strings.Split(out, "\n") {
		if isFullOID(line) {
			oids = append(oids, line)
		}
	}
	return oids, nil
}

// rwStartTrees computes each cloned repository's start tree, through TreeOfWith
// on the person's repository. Its gitlinks are the nested clones its index holds
// as gitlinks, each at its start head, as refreshStartTrees gives them in clone
// mode: a nested repository is counted by the nearest repository whose index
// holds it. Host git writes the temporary index and the objects of the tree
// only, and its new objects go to the clone's place git directory (objs), never
// to the person's object store; the person's index is not changed.
func rwStartTrees(ctx context.Context, g *Git, location string, clones []string, starts map[string]rwStart, objs map[string]gitDirAlts) (map[string]rwTree, error) {
	out := map[string]rwTree{}
	for _, c := range clones {
		abs := filepath.Join(location, filepath.FromSlash(c))
		od, ok := objs[c]
		if !ok {
			return nil, fmt.Errorf("checkout: rw mode: %s has no git directory of the place to take its start tree into", c)
		}
		env := []string{"GIT_OBJECT_DIRECTORY=" + filepath.Join(od.dst, "objects")}
		if len(od.objects) > 0 {
			env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(od.objects, string(filepath.ListSeparator)))
		}
		links := map[string]string{}
		for _, o := range clones {
			rel, inside := nestedRel(c, o)
			if !inside {
				continue
			}
			listed, err := g.Run(ctx, abs, "ls-files", "-s", "--", ":(literal)"+rel)
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(string(listed), gitlinkMode+" ") {
				links[rel] = starts[o].head
			}
		}
		tree, err := treeOfWithEnv(ctx, g, abs, links, env)
		if err != nil {
			return nil, err
		}
		out[c] = rwTree{tree: tree, links: links}
	}
	return out, nil
}

// nestedRel is o's path relative to the clone c when o lies inside c, and
// whether it does. The root "." holds every other clone.
func nestedRel(c, o string) (string, bool) {
	if o == c {
		return "", false
	}
	if c == "." {
		return o, true
	}
	if rest, ok := strings.CutPrefix(o, c+"/"); ok {
		return rest, true
	}
	return "", false
}
