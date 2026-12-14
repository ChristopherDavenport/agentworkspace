package checkout

// The docker maker's fetch: the places' ecosystems, and the bring-back of an
// ecosystem's files into a clone. Fetch itself is in place.go; this file holds
// its parts. The design is docs/checkout.md, Fetch.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/fetch"
)

// fetchPrepared is called with each fetch once it is prepared, before its
// commands run. A test sets it to see what the preparation found.
var fetchPrepared = func(*fetch.Prepared) {}

// broughtHook is called with a repository's clone once a fetch has brought its
// files back, before their diffs are made. A test sets it to change the clone in
// that window, such as replacing a brought file with a FIFO.
var broughtHook = func(clone string) {}

// ecosystemNamed is the ecosystem of the maker's config with the name, or nil.
func (m *DockerMaker) ecosystemNamed(name string) ecosystem.Ecosystem {
	for _, e := range m.o.Ecosystems {
		if e.Name() == name {
			return e
		}
	}
	return nil
}

// fetchHostsFor checks that each named ecosystem is in the maker's config and
// can fetch, and returns the hosts each one's fetch may reach, from the config
// alone: its request with no packages added, dependencies of the project root.
// A name the config does not hold, or an ecosystem with no fetch to run, is an
// error that Make returns before anything is made. With no names, it returns
// nil.
func (m *DockerMaker) fetchHostsFor(names []string) (map[string][]string, error) {
	var hosts map[string][]string
	for _, n := range names {
		eco := m.ecosystemNamed(n)
		if eco == nil {
			return nil, fmt.Errorf("checkout: ecosystem %q is not in the maker's config", n)
		}
		req, err := eco.Dependencies(".", nil)
		if err != nil {
			return nil, fmt.Errorf("checkout: ecosystem %q cannot fetch: %w", n, err)
		}
		if hosts == nil {
			hosts = map[string][]string{}
		}
		hosts[n] = slices.Clone(req.Hosts)
	}
	return hosts, nil
}

// recordedHosts is the requested hosts that Make recorded for the ecosystem, in
// the request's order, each once. A host the request names and Make did not
// record is dropped, so a fetch reaches only what the place was made with.
func recordedHosts(requested, recorded []string) []string {
	var out []string
	for _, h := range requested {
		if slices.Contains(recorded, h) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// fetchSite resolves dir, relative to the location, to the cloned repository
// that holds it: the one whose path is the longest that contains it. ok is false
// when no clone holds it: it lies in no repository, in an unclonable one, or in
// a directory the repository ignores (an overlay). rel is the directory relative
// to the repository's top, slash-separated, "." for the top itself.
func fetchSite(mf Manifest, dir string) (repo ManifestRepo, rel string, ok bool) {
	abs := filepath.Join(mf.Location, dir)
	best := -1
	for i, r := range mf.Repos {
		if r.Clone == "" || !contains(r.Path, abs) {
			continue
		}
		if best < 0 || len(r.Path) > len(mf.Repos[best].Path) {
			best = i
		}
	}
	if best < 0 {
		return ManifestRepo{}, "", false
	}
	repo = mf.Repos[best]
	for _, u := range mf.Unclonable {
		if len(u) > len(repo.Path) && contains(u, abs) {
			return ManifestRepo{}, "", false
		}
	}
	for _, ign := range mf.Ignored {
		ia := filepath.Join(mf.Location, ign)
		if contains(ia, abs) && contains(repo.Path, ia) {
			return ManifestRepo{}, "", false
		}
	}
	return repo, filepath.ToSlash(relTo(repo.Path, abs)), true
}

// fetchHead reads a repository's files at its start head from the person's
// repository, with host git: the content a file had when the place started, not
// what the clone holds now. A file the start head does not hold as a regular
// file is not ok. Host git never runs in the clone.
func fetchHead(ctx context.Context, g *Git, repo ManifestRepo) fetch.Head {
	return func(rel string) ([]byte, bool, error) {
		if repo.StartHead == "" {
			return nil, false, nil
		}
		listed, err := g.Run(ctx, repo.Path, "ls-tree", "-z", repo.StartHead, "--", rel)
		if err != nil {
			return nil, false, err
		}
		entry, _, _ := strings.Cut(string(listed), "\x00")
		meta, _, found := strings.Cut(entry, "\t")
		if !found {
			return nil, false, nil
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, false, nil
		}
		content, err := g.Run(ctx, repo.Path, "cat-file", "blob", fields[2])
		if err != nil {
			return nil, false, err
		}
		return content, true, nil
	}
}

// fetchTracked is the fetch's Tracked for repo: whether the repository's start
// head tracks a file under a directory, asked with host git (ls-tree in the
// person's repository, never in the clone). A walk enters a directory such as
// vendor or build only when that answer is yes, so a project's own files under
// one of those names are fetched.
func fetchTracked(ctx context.Context, g *Git, repo ManifestRepo) func(dir string) (bool, error) {
	return func(dir string) (bool, error) {
		if repo.StartHead == "" {
			return false, nil
		}
		listed, err := g.Run(ctx, repo.Path, "ls-tree", "-r", "-z", "--name-only", repo.StartHead, "--", dir)
		if err != nil {
			return false, err
		}
		return len(listed) > 0, nil
	}
}

// fetchRunner is the runner a fetch's commands run in: the maker's FetchRunner,
// or, when it names none, a container runner over the docker seam in the place's
// image, runtime, user, limits and temporary filesystems, reaching the fetch's
// hosts through the maker's FetchProxy. lockDir is the resolved lock directory.
func (m *DockerMaker) fetchRunner(mf Manifest, lockDir string) fetch.Runner {
	if m.o.FetchRunner != nil {
		return m.o.FetchRunner
	}
	return container.FetchRunner{
		Config: container.Config{
			Image:   mf.ImageID,
			Runtime: container.Runtime(mf.Runtime),
			User:    mf.User,
			Env:     placeEnv(m.o.Env),
			Tmpfs:   containerTmpfs(mf.Tmpfs),
			Limits: container.Limits{
				CPUs:        mf.Limits.CPUs,
				MemoryBytes: mf.Limits.MemoryBytes,
				PIDs:        int64(mf.Limits.PIDs),
			},
			Proxy: m.o.FetchProxy,
		},
		Options: []container.Option{container.WithDocker(m.o.Docker), container.WithLockDir(lockDir)},
	}
}

// offlineEnv is eco's offline variables as NAME=value entries, sorted by name,
// with the place's home directory expanded into each value.
func offlineEnv(eco ecosystem.Ecosystem) ([]string, error) {
	off := eco.Offline()
	var env []string
	for _, k := range slices.Sorted(maps.Keys(off)) {
		v, err := ecosystem.ExpandHome(off[k], placeHome)
		if err != nil {
			return nil, fmt.Errorf("offline variable %s: %w", k, err)
		}
		env = append(env, k+"="+v)
	}
	return env, nil
}

// imagePATH is the PATH the image sets for its processes, as Make recorded it in
// the manifest, or fixedPATH when the image sets none (docker's default). An
// image whose PATH is empty is the same case.
func (mf Manifest) imagePATH() string {
	if mf.ImagePath == "" {
		return fixedPATH
	}
	return mf.ImagePath
}

// imagePATH reads the PATH the image sets from the image's environment, named by
// its content id, and returns fixedPATH when it sets none. Only PATH is read: every
// other entry is ignored, so an image is never refused for another name (and
// container.ImageEnv, which refuses an entry that is not NAME=value, is not used).
// Docker's image inspect does not pull the image.
func imagePATH(ctx context.Context, d container.Docker, imageID string) (string, error) {
	out, err := runDocker(ctx, d, nil, "image", "inspect", "--format", "{{json .Config.Env}}", imageID)
	if err != nil {
		return "", fmt.Errorf("the environment: %w", err)
	}
	var env []string
	if err := json.Unmarshal(bytes.TrimSpace(out), &env); err != nil {
		return "", fmt.Errorf("the environment is not a list of strings: %w", err)
	}
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok && v != "" {
			return v, nil
		}
	}
	return fixedPATH, nil
}

// envNamesPATH is whether env, a list of NAME=value entries, sets PATH.
func envNamesPATH(env []string) bool {
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); name == "PATH" {
			return true
		}
	}
	return false
}

// The caps on a fetch's diffs: each at most diffCap bytes, and those of a fetch
// together at most diffTotal. A diff cut at diffCap ends with a marker line that
// fits within it.
const (
	diffCap   = 16 << 10
	diffTotal = 64 << 10
)

// fetchDiffs returns the diffs of the files a fetch brought, in the order it
// brought them. Each is the content the bring-back wrote (Brought.Data) against
// the file's content at the start head, and its path is relative to the location:
// rp is the repository's path relative to the location. The clone is not read
// again: a place may be writing it while this runs, so a file it replaced with a
// FIFO or a link would block or show another file. A file whose content is
// unchanged from the start head has none. Past diffTotal, the diffs not shown
// are counted by a last entry with an empty path.
func fetchDiffs(head fetch.Head, rp string, brought []fetch.Brought) []agentworkspace.FileDiff {
	var diffs []agentworkspace.FileDiff
	for _, b := range brought {
		text := headDiff(head, b.Path, b.Data)
		if text == "" {
			continue
		}
		diffs = append(diffs, agentworkspace.FileDiff{
			Path: filepath.Join(rp, filepath.FromSlash(b.Path)),
			Diff: capDiff(text),
		})
	}
	var out []agentworkspace.FileDiff
	total := 0
	for i, d := range diffs {
		if total+len(d.Diff) > diffTotal {
			return append(out, agentworkspace.FileDiff{Diff: fmt.Sprintf("[more diffs not shown: %d files]", len(diffs)-i)})
		}
		total += len(d.Diff)
		out = append(out, d)
	}
	return out
}

// headDiff is the unified diff of cur, the content a bring-back wrote at rel,
// against rel's content at head, "" when the two are the same. A start content
// it cannot read gives a diff that says so, so a fetch's result is never missing
// a file it brought without a word.
func headDiff(head fetch.Head, rel string, cur []byte) string {
	old, ok, err := head(rel)
	if err != nil {
		return "[diff not shown: " + err.Error() + "]"
	}
	if !ok {
		old = nil // a file the start head does not hold is empty there
	}
	return fetch.DiffText(old, cur)
}

// capDiff returns text, cut to leave room for its marker when it is longer than
// diffCap. A cut text ends, after a newline, with "[diff cut at N bytes]", N
// being the bytes of text shown. The cut is made on a rune boundary.
func capDiff(text string) string {
	if len(text) <= diffCap {
		return text
	}
	const room = 32 // the newline and the marker line, which is at most 26 bytes
	n := diffCap - room
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	kept := text[:n]
	if !strings.HasSuffix(kept, "\n") {
		kept += "\n"
	}
	return kept + fmt.Sprintf("[diff cut at %d bytes]\n", n)
}

// tailBytes is the last fetch.MaxOutput bytes of s.
func tailBytes(s string) string {
	if len(s) > fetch.MaxOutput {
		return s[len(s)-fetch.MaxOutput:]
	}
	return s
}

// fetchInto runs eco's fetch for the directory rel of repo, a repository the
// place holds a clone of, and brings what it changed into that clone. The
// request is the ecosystem's, built for rel with add; its preparation reads the
// clone and the person's repository at the start head; its commands run in the
// fetch's runner, and the files it changed come back into the clone all or
// nothing. Then the ecosystem's after-fetch steps run in the place, from rel,
// when the fetch landed. A refusal of the request, of its preparation or of a
// command is a result; an error is one the runner or the maker could not meet.
// The caller holds the place's turn and the place lp.
func (m *DockerMaker) fetchInto(ctx context.Context, id string, lp *livePlace, mf Manifest, eco ecosystem.Ecosystem, repo ManifestRepo, rel string, add []string) (agentworkspace.FetchResult, error) {
	dir, err := m.placeDir(id)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}
	fr, err := eco.Dependencies(rel, add)
	if err != nil {
		return agentworkspace.FetchResult{Failed: err.Error()}, nil
	}
	recorded, ok := mf.FetchHosts[eco.Name()]
	if !ok {
		return agentworkspace.FetchResult{Failed: fmt.Sprintf("ecosystem %q has no fetch hosts recorded for this place", eco.Name())}, nil
	}
	fr.Hosts = recordedHosts(fr.Hosts, recorded)
	lockDir, err := resolvedDir(m.o.LockDir)
	if err != nil {
		return agentworkspace.FetchResult{}, err
	}

	// The work directory is the fetch's input and staging, made empty under the
	// place's scratch directory. It is removed unless the fetch named caches: a
	// staged cache stays there for the step that brings caches into the place.
	scratch := filepath.Join(dir, scratchDir)
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: fetch in place %s: %w", id, err)
	}
	work, err := os.MkdirTemp(scratch, "fetch-")
	if err != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: fetch in place %s: %w", id, err)
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(work)
		}
	}()

	root, err := os.OpenRoot(repo.Clone)
	if err != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: fetch in place %s: the clone: %w", id, err)
	}
	defer root.Close()
	p, err := fetch.Prepare(root, fr, fetchHead(ctx, m.o.Git, repo), work, fetch.Options{Tracked: fetchTracked(ctx, m.o.Git, repo)})
	if err != nil {
		return agentworkspace.FetchResult{Failed: "the fetch is refused: " + err.Error()}, nil
	}
	fetchPrepared(p)

	// The runner's own error is the maker's; a command that fails is a result.
	runner := m.fetchRunner(mf, lockDir)
	var runErr error
	run := fetch.RunnerFunc(func(ctx context.Context, job fetch.Job) (fetch.Result, error) {
		res, err := runner.Run(ctx, job)
		runErr = err
		return res, err
	})
	out, err := fetch.Fetch(ctx, p, run, repo.Clone)
	if runErr != nil {
		return agentworkspace.FetchResult{}, fmt.Errorf("checkout: fetch in place %s: %w", id, runErr)
	}
	keep = len(fr.Caches) > 0

	res := agentworkspace.FetchResult{Ran: true, Exit: out.Run.Exit, Output: out.Run.Output}
	switch {
	case out.Run.Failed != "":
		res.Failed = fmt.Sprintf("%s exited %d", out.Run.Failed, out.Run.Exit)
		return res, nil
	case err != nil:
		res.Failed = err.Error()
		return res, nil
	}
	rp := relTo(mf.Location, repo.Path)
	for _, b := range out.Brought {
		res.Files = append(res.Files, filepath.Join(rp, filepath.FromSlash(b.Path)))
	}
	broughtHook(repo.Clone)
	res.Diffs = fetchDiffs(fetchHead(ctx, m.o.Git, repo), rp, out.Brought)

	steps := eco.AfterFetch()
	if len(steps) == 0 {
		return res, nil
	}
	env, err := offlineEnv(eco)
	if err != nil {
		res.Failed = "after-fetch: " + err.Error()
		return res, nil
	}
	// The steps run with the PATH DockerOptions.Env sets, which the place's
	// container already runs with, else with the image's PATH recorded at Make,
	// where the image's tools are; the fixed PATH misses e.g. /usr/local/cargo/bin.
	if !envNamesPATH(m.o.Env) {
		env = append([]string{"PATH=" + mf.imagePATH()}, env...)
	}
	for _, cmd := range steps {
		if len(cmd) == 0 {
			res.Failed = "after-fetch: an empty command"
			return res, nil
		}
		argv := append([]string{"/bin/sh", "-c", `exec "$@"`, "sh"}, cmd...)
		so, se, exit, xerr := lp.c.Exec(ctx, argv, env, filepath.Join(repo.Path, rel), nil)
		if xerr != nil || exit != 0 {
			detail := fmt.Sprintf("exited %d", exit)
			if xerr != nil {
				detail = xerr.Error()
			}
			res.Failed = fmt.Sprintf("after-fetch %s: %s", strings.Join(cmd, " "), detail)
			res.Exit = exit
			res.Output = tailBytes(string(so) + string(se))
			return res, nil
		}
	}
	return res, nil
}
