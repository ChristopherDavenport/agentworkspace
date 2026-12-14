package checkout

import (
	"context"
	"path/filepath"
	"testing"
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
