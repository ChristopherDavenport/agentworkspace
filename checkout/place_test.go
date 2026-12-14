package checkout

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace"
)

// TestDockerDiscardsListsTheOutsideUpper makes a place over a folder of two
// repositories, which has an outside overlay, and points that overlay's upper
// directory at a temporary one holding a file the folder does not. Discards
// lists that file, and an id the maker does not hold in the right form is
// refused before any path is made from it.
func TestDockerDiscardsListsTheOutsideUpper(t *testing.T) {
	f := newDockerFixture(t)
	ctx := context.Background()
	made, err := f.m.Make(ctx, makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	upper := filepath.Join(t.TempDir(), "upper")
	mkdir(t, upper)
	writeFile(t, filepath.Join(upper, "top.txt"), "written outside\n")
	if err := UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = upper }); err != nil {
		t.Fatal(err)
	}

	dl, err := f.m.Discards(ctx, made.ID)
	if err != nil {
		t.Fatalf("Discards: %v", err)
	}
	if dl.Total != 1 || len(dl.Items) != 1 || dl.Items[0].Path != "top.txt" || dl.Items[0].Kind != "file" {
		t.Errorf("Discards = %+v, want the one file top.txt", dl)
	}
	if _, err := f.m.Discards(ctx, "../x"); err == nil {
		t.Error("Discards of a place id that is not twelve hex digits did not fail")
	}
}

// TestDockerDiscardsOfAPlaceWithNoOutsideOverlay has nothing to list when the
// place's manifest names no outside upper, as for a Location that is one
// repository.
func TestDockerDiscardsOfAPlaceWithNoOutsideOverlay(t *testing.T) {
	f := newDockerFixture(t)
	made, err := f.m.Make(context.Background(), makeRequest(f.ws))
	if err != nil {
		t.Fatal(err)
	}
	dir := onlyPlace(t, f.state)
	if err := UpdateManifest(dir, func(mf *Manifest) { mf.OutsideUpper = "" }); err != nil {
		t.Fatal(err)
	}

	dl, err := f.m.Discards(context.Background(), made.ID)
	if err != nil {
		t.Fatalf("Discards: %v", err)
	}
	if dl.Total != 0 || len(dl.Items) != 0 || dl.Bytes != 0 {
		t.Errorf("Discards = %+v, want nothing", dl)
	}
}

// TestDockerStatusReadsEachRepository has the place's status script answer for
// a and b: a's line gives its head, branch, dirty count and ahead count, and b
// has failed. Status names each repository relative to the Location, asks the
// script for a's start head, and gives b zero values.
func TestDockerStatusReadsEachRepository(t *testing.T) {
	f, pd, dir, _, mf := packFixture(t)
	a, b := mf.Repos[0], mf.Repos[1]
	id := filepath.Base(dir)
	oid := strings.Repeat("2", 40)
	var call string
	pd.answer = func(joined string, _ io.Reader) (int, string, bool) {
		if strings.Contains(joined, StatusScript) {
			call = joined
			return 0, "status " + oid + " main 2 1 " + a.Path + "\nfailed " + b.Path + "\n", true
		}
		return 0, "", false
	}

	st, err := f.m.Status(context.Background(), id)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	want := []agentworkspace.RepoStatus{
		{Path: "a", Head: oid, Branch: "main", Dirty: 2, Ahead: 1},
		{Path: "b"},
	}
	if !slices.Equal(st.Repos, want) {
		t.Errorf("Status repos = %+v, want %+v", st.Repos, want)
	}
	if !strings.Contains(call, " "+a.Path+" 1 "+a.StartHead) || !strings.Contains(call, " "+b.Path+" 1 "+b.StartHead) {
		t.Errorf("the status script's arguments do not carry each repository's start: %s", call)
	}
}
