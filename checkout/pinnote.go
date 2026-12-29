package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// pinsDir is the directory, in the state directory, of a pinRecord for each place
// that ended with work kept. The bundle kept needs the place's pins, so they stay
// as long as its directory does; the person ends that by removing the directory, and
// the record, which is not in it, is how a later Sweep knows where the pins are.
const pinsDir = "pins"

// notePins records where the ended place of the directory dir has its pins.
func notePins(dir string, mf Manifest) error {
	rec := pinRecord{ID: filepath.Base(dir)}
	for _, mr := range mf.Repos {
		rec.Repos = append(rec.Repos, mr.Path)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	file := pinNote(dir)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fmt.Errorf("checkout: record the pins of a kept place: %w", err)
	}
	return writeAtomic(filepath.Dir(file), file, data)
}

// pinNote is the file that records the pins of the place of the directory dir.
func pinNote(dir string) string {
	return filepath.Join(filepath.Dir(dir), pinsDir, filepath.Base(dir)+".json")
}

// sweepPins removes the pins of each kept place whose directory is gone, with its
// record. A repository git cannot read may be away, as on a disk that is not mounted,
// so the record stays until every repository it names was reached.
func sweepPins(ctx context.Context, g *Git, stateDir string) error {
	entries, err := os.ReadDir(filepath.Join(stateDir, pinsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !placeIDPattern.MatchString(id) {
			continue
		}
		dir := filepath.Join(stateDir, id)
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := sweepPinNote(ctx, g, id, pinNote(dir)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sweepPinNote removes the pins that file records for the place id, and file.
func sweepPinNote(ctx context.Context, g *Git, id, file string) error {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // another sweep did it
	}
	if err != nil {
		return err
	}
	var rec pinRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return fmt.Errorf("checkout: %s: %w", file, err)
	}
	if rec.ID != id {
		return fmt.Errorf("checkout: %s is the record of place %q, so its pins are left", file, rec.ID)
	}
	away := false
	for _, repo := range rec.Repos {
		gone, err := notARepo(ctx, g, repo)
		if err != nil {
			return err
		}
		if gone {
			away = true
			continue
		}
		if err := Unpin(ctx, g, repo, id); err != nil {
			return err
		}
	}
	if away {
		return nil
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
