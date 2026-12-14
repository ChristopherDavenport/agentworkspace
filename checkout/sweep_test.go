package checkout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// sweepDocker is a container.Docker for the sweep tests. It keeps the containers
// a place's run makes, by name and id, with the owner label the run gave and a
// running state, as docker does, and answers the inspect, ps and rm commands that
// Attach, Remove and Close give for them. Every other command goes to the
// packDocker it wraps.
type sweepDocker struct {
	*packDocker
	mu     sync.Mutex
	nextID int
	boxes  map[string]*sweepBox // by id
}

// sweepBox is a container a run made: its name and id, the owner label the run
// gave it, and whether it runs.
type sweepBox struct {
	name, id, owner, user string
	running               bool
}

func newSweepDocker(pd *packDocker) *sweepDocker {
	return &sweepDocker{packDocker: pd, boxes: map[string]*sweepBox{}}
}

// Run answers a command for a container the sweepDocker keeps, and gives every
// other command to the packDocker.
func (s *sweepDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if exit, ok := s.answer(args, stdout, stderr); ok {
		return exit, nil
	}
	return s.packDocker.Run(ctx, args, stdin, stdout, stderr)
}

// answer answers args when it is a command for a container of the sweepDocker,
// records it as a call, and reports that it did.
func (s *sweepDocker) answer(args []string, stdout, stderr io.Writer) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out, errOut string
	exit := 0
	switch {
	case len(args) > 1 && args[0] == "run" && args[1] == "-d":
		s.nextID++
		b := &sweepBox{name: argAfter(args, "--name"), id: fmt.Sprintf("%064x", s.nextID), owner: argValue(args, container.OwnerLabel), user: argAfter(args, "--user"), running: true}
		s.boxes[b.id] = b
		out = b.id + "\n"
	case len(args) > 2 && args[0] == "inspect" && args[1] == "--type" && args[2] == "container":
		b := s.boxes[args[len(args)-1]]
		if b == nil {
			errOut, exit = "Error: No such container: "+args[len(args)-1]+"\n", 1
			break
		}
		doc := map[string]any{
			"Name":   "/" + b.name,
			"Id":     b.id,
			"Image":  "sha256:" + strings.Repeat("a", 64),
			"State":  map[string]bool{"Running": b.running},
			"Config": map[string]any{"User": b.user, "Labels": map[string]string{container.OwnerLabel: b.owner}},
		}
		data, err := json.Marshal(doc)
		if err != nil {
			panic(err)
		}
		out = string(data) + "\n"
	case len(args) > 0 && args[0] == "ps" && nameFilter(args) != "":
		for _, b := range s.boxes {
			if b.name == nameFilter(args) {
				state := "exited"
				if b.running {
					state = "running"
				}
				out = fmt.Sprintf("%s\t%s\t%s\t1\t%s\n", b.name, b.id, state, b.owner)
			}
		}
	case len(args) > 3 && args[0] == "rm" && args[1] == "-f" && args[2] == "-v":
		if _, ok := s.boxes[args[3]]; !ok {
			errOut, exit = "Error: No such container: "+args[3]+"\n", 1
			break
		}
		delete(s.boxes, args[3])
	default:
		return 0, false
	}
	s.packDocker.fakeDocker.mu.Lock()
	s.packDocker.fakeDocker.calls = append(s.packDocker.fakeDocker.calls, strings.Join(args, " "))
	s.packDocker.fakeDocker.mu.Unlock()
	if stdout != nil {
		io.WriteString(stdout, out)
	}
	if stderr != nil {
		io.WriteString(stderr, errOut)
	}
	return exit, true
}

// setRunning sets whether the container named name runs; a stopped one is
// running false.
func (s *sweepDocker) setRunning(name string, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boxes {
		if b.name == name {
			b.running = running
		}
	}
}

// drop forgets the container named name, as if docker had removed it.
func (s *sweepDocker) drop(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, b := range s.boxes {
		if b.name == name {
			delete(s.boxes, id)
		}
	}
}

// has is whether a container named name is kept.
func (s *sweepDocker) has(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.boxes {
		if b.name == name {
			return true
		}
	}
	return false
}

// argAfter is the argument after flag in args, or "".
func argAfter(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// argValue is the value of the first argument that is name=value, or "".
func argValue(args []string, name string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

// nameFilter is the name a ps command filters for exactly, as its name=^x$
// filter gives it, or "".
func nameFilter(args []string) string {
	for _, a := range args {
		if n, ok := strings.CutPrefix(a, "name=^"); ok {
			return strings.TrimSuffix(n, "$")
		}
	}
	return ""
}

// newSweepFixture is a docker fixture whose maker runs its containers on a
// sweepDocker over the pack answers.
func newSweepFixture(t *testing.T) (*dockerFixture, *packDocker, *sweepDocker) {
	t.Helper()
	f := newDockerFixture(t)
	pd := &packDocker{fakeDocker: f.docker}
	sd := newSweepDocker(pd)
	f.m.o.Docker = sd
	return f, pd, sd
}

// madePlace makes a place over the fixture's folder, which stays live in the
// maker. It returns the place's id and its state directory.
func madePlace(t *testing.T, f *dockerFixture) (string, string) {
	t.Helper()
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	return made.ID, filepath.Join(f.state, made.ID)
}

// crashed takes the live place id out of the maker, as a process that exited
// would leave it: the maker holds nothing of it, and its locks are free. The
// state directory's lock is given back. The container's lock is the file the
// maker's container holds; removing the file leaves that held file unlinked, so
// the next lock of the name is free, as it is once a process has exited.
func crashed(t *testing.T, f *dockerFixture, id string) {
	t.Helper()
	f.m.mu.Lock()
	lp := f.m.live[id]
	delete(f.m.live, id)
	f.m.mu.Unlock()
	if lp == nil {
		t.Fatalf("place %s is not live", id)
	}
	if err := lp.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	lockDir, err := filepath.EvalSymlinks(f.m.o.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(lockDir, placePrefix+id+".lock")); err != nil {
		t.Fatal(err)
	}
}

// mustManifest reads the manifest of the place directory dir.
func mustManifest(t *testing.T, dir string) Manifest {
	t.Helper()
	mf, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return mf
}

// manifestBytes is the manifest file of the place directory dir, as written.
func manifestBytes(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestSweepFinishesUnmakesOrKeepsEachPlace leaves one place of each kind in one
// state directory and sweeps it. A live place is not listed. A place another
// holder has locked is busy, and one whose manifest is unreadable is failed,
// both untouched. A place whose Make did not finish is unmade. A place that
// ended with its work kept, and one that was abandoned, are kept. A place whose
// container is gone, and one whose container is stopped, fail as rerun is not
// built yet, the stopped container removed first. A place whose container runs
// is returned, and its branch lands.
func TestSweepFinishesUnmakesOrKeepsEachPlace(t *testing.T) {
	ctx := context.Background()
	f, pd, sd := newSweepFixture(t)
	g := f.g

	live, liveDir := madePlace(t, f)
	mfLive := mustManifest(t, liveDir)
	a, b := mfLive.Repos[0], mfLive.Repos[1]
	noMove := strings.Repeat("1", 40)
	pd.answer = packAnswers(a, b, noMove, "0123456789")

	busy, busyDir := madePlace(t, f)
	crashed(t, f, busy)
	held, err := LockDir(busyDir)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock()
	busyBefore := manifestBytes(t, busyDir)

	bad := "0123456789ab"
	badDir := filepath.Join(f.state, bad)
	writeFile(t, filepath.Join(badDir, "manifest.json"), "{not json")

	unmade, unmadeDir := madePlace(t, f)
	crashed(t, f, unmade)
	if err := UpdateManifest(unmadeDir, func(mf *Manifest) { mf.Made = false }); err != nil {
		t.Fatal(err)
	}
	mfUnmade := mustManifest(t, unmadeDir)

	ended, endedDir := madePlace(t, f)
	f.m.o.MaxBundle = 4
	if _, err := f.m.Return(ctx, ended); err != nil {
		t.Fatalf("Return: %v", err)
	}
	f.m.o.MaxBundle = defaultMaxBundle
	if mf := mustManifest(t, endedDir); !mf.Ended {
		t.Fatal("the place a return kept is not marked ended")
	}
	endedBefore := manifestBytes(t, endedDir)

	abandoned, abandonedDir := madePlace(t, f)
	if _, err := f.m.Abandon(ctx, abandoned); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	abandonedBefore := manifestBytes(t, abandonedDir)

	gone, goneDir := madePlace(t, f)
	crashed(t, f, gone)
	sd.drop(placePrefix + gone)
	goneBefore := manifestBytes(t, goneDir)

	stopped, stoppedDir := madePlace(t, f)
	crashed(t, f, stopped)
	sd.setRunning(placePrefix+stopped, false)
	mfStopped := mustManifest(t, stoppedDir)

	ret, retDir := madePlace(t, f)
	crashed(t, f, ret)
	mfRet := mustManifest(t, retDir)
	ra := mfRet.Repos[0]
	hostAlternates(t, ra)
	gitRun(t, g, ra.Clone, "config", "commit.gpgsign", "false")
	commit(t, g, ra.Clone, "agent.txt", "the agent's work\n")
	newA := gitRun(t, g, ra.Clone, "rev-parse", "HEAD")
	bundleBytes, err := os.ReadFile(bundleOf(t, g, ra, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	pd.answer = packAnswers(ra, mfRet.Repos[1], newA, string(bundleBytes))

	out, err := f.m.Sweep(ctx)
	if err == nil {
		t.Error("Sweep's failed places are not joined into its error")
	}
	if !slices.IsSortedFunc(out, func(x, y agentworkspace.Swept) int { return strings.Compare(x.ID, y.ID) }) {
		t.Errorf("Sweep lists places out of id order: %+v", out)
	}
	got := map[string]agentworkspace.Swept{}
	for _, s := range out {
		got[s.ID] = s
	}
	want := map[string]string{
		busy:      sweepBusy,
		bad:       sweepFailed,
		unmade:    sweepUnmade,
		ended:     sweepKept,
		abandoned: sweepKept,
		gone:      sweepFailed,
		stopped:   sweepFailed,
		ret:       sweepReturned,
	}
	if _, ok := got[live]; ok {
		t.Errorf("the live place %s is listed: %+v", live, got[live])
	}
	if len(out) != len(want) {
		t.Errorf("Sweep listed %d places, want %d: %+v", len(out), len(want), out)
	}
	for id, action := range want {
		if got[id].Action != action {
			t.Errorf("place %s: action %q (%s), want %q", id, got[id].Action, got[id].Err, action)
		}
	}

	// The live place is still held and its directory is kept.
	if !f.m.holds(live) {
		t.Error("the live place is no longer held")
	}
	if _, err := os.Stat(liveDir); err != nil {
		t.Errorf("the live place's directory: %v", err)
	}

	// The busy place is untouched: its container runs, its manifest is as it was.
	if manifestBytes(t, busyDir) != busyBefore || !sd.has(placePrefix+busy) {
		t.Error("the busy place was touched")
	}

	// The unreadable place is untouched, and its failure names the manifest.
	if data := manifestBytes(t, badDir); data != "{not json" {
		t.Errorf("the unreadable place's manifest was changed to %q", data)
	}
	if !strings.Contains(got[bad].Err, "manifest") {
		t.Errorf("the unreadable place's error = %q, want it to name the manifest", got[bad].Err)
	}

	// The unmade place: its container, overlays, pins, clones and directory go.
	requireCalls(t, f.docker, "rm -f -v "+mfUnmade.ContainerID, true)
	if _, err := os.Stat(unmadeDir); !os.IsNotExist(err) {
		t.Errorf("the unmade place's directory is kept: %v", err)
	}
	for _, mr := range mfUnmade.Repos {
		if _, err := os.Stat(mr.Clone); !os.IsNotExist(err) {
			t.Errorf("the unmade place's clone %s is kept: %v", mr.Clone, err)
		}
		if pins := gitRun(t, g, mr.Path, "for-each-ref", "refs/workspace-pin/"+unmade+"/"); pins != "" {
			t.Errorf("the unmade place's pins are left in %s: %s", mr.Path, pins)
		}
	}
	if sd.has(placePrefix + unmade) {
		t.Error("the unmade place's container is kept")
	}

	// The kept places are untouched, and keep their clones.
	if manifestBytes(t, endedDir) != endedBefore {
		t.Error("the ended place's manifest was changed")
	}
	if _, err := os.Stat(mustManifest(t, endedDir).Repos[0].Clone); err != nil {
		t.Errorf("the ended place's kept clone is gone: %v", err)
	}
	if manifestBytes(t, abandonedDir) != abandonedBefore {
		t.Error("the abandoned place's manifest was changed")
	}

	// The gone place fails as rerun is not built yet, and keeps its directory.
	if !strings.Contains(got[gone].Err, "not built yet") {
		t.Errorf("the gone place's error = %q, want the rerun not built", got[gone].Err)
	}
	if _, err := os.Stat(goneDir); err != nil {
		t.Errorf("the gone place's directory: %v", err)
	}
	if manifestBytes(t, goneDir) != goneBefore {
		t.Error("the gone place's manifest was changed")
	}

	// The stopped place's container is removed first, then it fails as the gone
	// place does.
	requireCalls(t, f.docker, "rm -f -v "+mfStopped.ContainerID, true)
	if sd.has(placePrefix + stopped) {
		t.Error("the stopped place's container is kept")
	}
	if !strings.Contains(got[stopped].Err, "not built yet") {
		t.Errorf("the stopped place's error = %q, want the rerun not built", got[stopped].Err)
	}

	// The returned place's work landed on its branch, and its directory is gone.
	if head := gitRun(t, g, ra.Path, "rev-parse", "--verify", "workspace/"+ret+"/main"); head != newA {
		t.Errorf("workspace/%s/main = %s, want the agent's commit %s", ret, head, newA)
	}
	if _, err := os.Stat(retDir); !os.IsNotExist(err) {
		t.Errorf("the returned place's directory is kept: %v", err)
	}
	if f.m.holds(ret) {
		t.Error("the returned place is still held")
	}
}
