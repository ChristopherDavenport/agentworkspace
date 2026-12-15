package checkout

import (
	"archive/tar"
	"bytes"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ingToken is the token the script tests give IngestScript: 16 lowercase hex digits.
const ingToken = "0123456789abcdef"

// ingPlanOf plans the staged cache name in staging for place, replacing the slash
// patterns replace, and returns the plan.
func ingPlanOf(t *testing.T, staging, name, place string, replace ...string) ingestPlan {
	t.Helper()
	plan, err := ingPlanBounded(t, staging, []ingestCache{
		{Name: name, StagingName: name, PlacePath: place, Replace: replace, Writable: true},
	}, ingestBounds{})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// ingInPlace runs IngestScript for cache 0 of plan into place, with the stream
// writeIngestCacheTar makes, and returns its standard output and exit status.
func ingInPlace(t *testing.T, plan ingestPlan, place string) ([]byte, int) {
	t.Helper()
	var buf bytes.Buffer
	if err := writeIngestCacheTar(&buf, plan, 0); err != nil {
		t.Fatal(err)
	}
	return runSh(t, scriptEnv(t), buf.Bytes(), IngestScript, IngestArgs(place, ingToken)...)
}

// ingTarWith is a tar stream holding exactly the files given, by name, with their
// content. Directories are not added.
func ingTarWith(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		content := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ingCustomTar is a stream as the in-place step reads a cache: an entries file with
// the content given, a data directory, the directories above each file under it,
// and each file, which files maps from its path under data/ to its content.
func ingCustomTar(t *testing.T, entries string, files map[string]string) []byte {
	t.Helper()
	all := map[string]string{"entries": entries, "data/": ""}
	dirs := map[string]bool{}
	for name, content := range files {
		for d := path.Dir(name); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
		all["data/"+name] = content
	}
	for d := range dirs {
		all["data/"+d+"/"] = ""
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(all[name]))}
		if strings.HasSuffix(name, "/") {
			h = &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(all[name])); err != nil {
			t.Fatal(err)
		}
	}
	// end comes last, as writeIngestCacheTar writes it: the script installs nothing
	// from a stream without it.
	if err := tw.WriteHeader(&tar.Header{Name: "end", Typeflag: tar.TypeReg, Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ingNoTmp fails the test when the place holds a temporary directory of the script.
func ingNoTmp(t *testing.T, place string) {
	t.Helper()
	entries, _ := os.ReadDir(place)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".agentworkspace-ingest-") {
			t.Errorf("the temporary directory %s is left in the place", e.Name())
		}
	}
}

// ingRead is the content of the file p, failing the test when it cannot be read.
func ingRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ingLinkTo makes a link at p to target, its parent existing.
func ingLinkTo(t *testing.T, target, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// ingOutput is the one line IngestScript prints for a run: moved and skipped counts.
func ingOutput(moved, skipped int) string {
	return "moved " + strconv.Itoa(moved) + " skipped " + strconv.Itoa(skipped) + "\n"
}

func TestIngestScriptMovesAMissingDirWhole(t *testing.T) {
	// index is absent from the place, so it moves whole, and every line under it is
	// skipped: index/ghost has no data, and is reached only if index were merged.
	place := filepath.Join(t.TempDir(), "cache")
	tarBytes := ingCustomTar(t, "k index\nk index/ab\nk index/ab/x\nk index/ghost\n", map[string]string{"index/ab/x": "idx"})
	out, status := runSh(t, scriptEnv(t), tarBytes, IngestScript, IngestArgs(place, ingToken)...)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(1, 0) {
		t.Errorf("output %q, want %q", out, ingOutput(1, 0))
	}
	if got := ingRead(t, filepath.Join(place, "index", "ab", "x")); got != "idx" {
		t.Errorf("index/ab/x = %q, want idx", got)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptMergesIntoAnExistingDir(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/index/new", "n")
	place := t.TempDir()
	ingWrite(t, place, "index/old", "o")

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(1, 0) {
		t.Errorf("output %q, want %q", out, ingOutput(1, 0))
	}
	if got := ingRead(t, filepath.Join(place, "index", "old")); got != "o" {
		t.Errorf("index/old = %q, want the place's own o", got)
	}
	if got := ingRead(t, filepath.Join(place, "index", "new")); got != "n" {
		t.Errorf("index/new = %q, want n", got)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptKeepsAnExistingFile(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/config.json", "theirs")
	place := t.TempDir()
	ingWrite(t, place, "config.json", "mine")

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(0, 1) {
		t.Errorf("output %q, want %q", out, ingOutput(0, 1))
	}
	if got := ingRead(t, filepath.Join(place, "config.json")); got != "mine" {
		t.Errorf("config.json = %q, want the place's own mine", got)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptReplacesAnExistingFile(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/config.json", "theirs")
	place := t.TempDir()
	ingWrite(t, place, "config.json", "mine")

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place, "config.json"), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(1, 0) {
		t.Errorf("output %q, want %q", out, ingOutput(1, 0))
	}
	if got := ingRead(t, filepath.Join(place, "config.json")); got != "theirs" {
		t.Errorf("config.json = %q, want the staged theirs", got)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptSkipsAReplaceOverADirectory(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/x", "new")
	place := t.TempDir()
	ingWrite(t, place, "x/inner", "keep")

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place, "x"), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(0, 1) {
		t.Errorf("output %q, want %q", out, ingOutput(0, 1))
	}
	if fi, err := os.Lstat(filepath.Join(place, "x")); err != nil || !fi.IsDir() {
		t.Fatalf("x is not a directory any more: %v", err)
	}
	if got := ingRead(t, filepath.Join(place, "x", "inner")); got != "keep" {
		t.Errorf("x/inner = %q, want keep", got)
	}
}

func TestIngestScriptReplacesALinkNotItsTarget(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/link", "new")
	outside := t.TempDir()
	ingWrite(t, outside, "secret", "s")
	place := t.TempDir()
	ingLinkTo(t, outside, filepath.Join(place, "link"))

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place, "link"), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(1, 0) {
		t.Errorf("output %q, want %q", out, ingOutput(1, 0))
	}
	fi, err := os.Lstat(filepath.Join(place, "link"))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("link is not a regular file after the replace: %v, %v", fi, err)
	}
	if got := ingRead(t, filepath.Join(place, "link")); got != "new" {
		t.Errorf("link = %q, want new", got)
	}
	if got := ingRead(t, filepath.Join(outside, "secret")); got != "s" {
		t.Errorf("the outside directory's secret = %q, want it untouched", got)
	}
}

func TestIngestScriptKeepsNotFollowingADanglingLink(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/d", "x")
	missing := filepath.Join(t.TempDir(), "missing")
	place := t.TempDir()
	ingLinkTo(t, missing, filepath.Join(place, "d"))

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(0, 1) {
		t.Errorf("output %q, want %q", out, ingOutput(0, 1))
	}
	if fi, err := os.Lstat(filepath.Join(place, "d")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("d is not the link it was: %v, %v", fi, err)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Errorf("the link's target was made: %v", err)
	}
}

func TestIngestScriptSkipsAConflictingDirAndItsSubtree(t *testing.T) {
	// x is a link to a directory outside the place, and x is a directory in the
	// cache: x is skipped, and x/child is not written through the link.
	staging := t.TempDir()
	ingWrite(t, staging, "c/x/child", "c")
	outside := t.TempDir()
	place := t.TempDir()
	ingLinkTo(t, outside, filepath.Join(place, "x"))

	out, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 0 {
		t.Fatalf("exit %d, want 0", status)
	}
	if string(out) != ingOutput(0, 1) {
		t.Errorf("output %q, want %q", out, ingOutput(0, 1))
	}
	if fi, err := os.Lstat(filepath.Join(place, "x")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("x is not the link it was: %v, %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "child")); !os.IsNotExist(err) {
		t.Errorf("child was written outside the place through the link: %v", err)
	}
}

func TestIngestScriptRefusesAnExistingTmp(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/a", "a")
	place := t.TempDir()
	if err := os.Mkdir(filepath.Join(place, ".agentworkspace-ingest-"+ingToken), 0o755); err != nil {
		t.Fatal(err)
	}

	_, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 5 {
		t.Fatalf("exit %d, want 5", status)
	}
	if _, err := os.Lstat(filepath.Join(place, "a")); !os.IsNotExist(err) {
		t.Errorf("a was brought into the place past its own refusal: %v", err)
	}
}

func TestIngestScriptRefusesAPlaceThatIsALink(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, staging, "c/a", "a")
	target := t.TempDir()
	place := filepath.Join(t.TempDir(), "cache")
	ingLinkTo(t, target, place)

	_, status := ingInPlace(t, ingPlanOf(t, staging, "c", place), place)
	if status != 4 {
		t.Fatalf("exit %d, want 4", status)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the link's target holds %d entries, want none", len(entries))
	}
}

func TestIngestScriptNeedsTarOnThePath(t *testing.T) {
	place := filepath.Join(t.TempDir(), "cache")
	tarBytes := ingCustomTar(t, "k a\n", map[string]string{"a": "a"})
	_, status := runSh(t, []string{"PATH=/nonexistent"}, tarBytes, IngestScript, IngestArgs(place, ingToken)...)
	if status != 3 {
		t.Fatalf("exit %d, want 3", status)
	}
	if _, err := os.Lstat(place); !os.IsNotExist(err) {
		t.Errorf("the place was made before the refusal: %v", err)
	}
}

func TestIngestScriptRemovesItsTmpWhenTheTarFails(t *testing.T) {
	place := t.TempDir()
	_, status := runSh(t, scriptEnv(t), []byte("not a tar stream"), IngestScript, IngestArgs(place, ingToken)...)
	if status != 6 {
		t.Fatalf("exit %d, want 6", status)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptNeedsItsEntriesFile(t *testing.T) {
	place := t.TempDir()
	tarBytes := ingTarWith(t, map[string]string{"data/a": "a"})
	_, status := runSh(t, scriptEnv(t), tarBytes, IngestScript, IngestArgs(place, ingToken)...)
	if status != 6 {
		t.Fatalf("exit %d, want 6", status)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptExitsSevenAfterAFailedMoveAndKeepsTheRest(t *testing.T) {
	// ghost is listed but has no data, so its move fails; ok is still brought.
	place := t.TempDir()
	tarBytes := ingCustomTar(t, "k ghost\nk ok\n", map[string]string{"ok": "fine"})
	out, status := runSh(t, scriptEnv(t), tarBytes, IngestScript, IngestArgs(place, ingToken)...)
	if status != 7 {
		t.Fatalf("exit %d, want 7", status)
	}
	if string(out) != ingOutput(1, 0) {
		t.Errorf("output %q, want %q", out, ingOutput(1, 0))
	}
	if got := ingRead(t, filepath.Join(place, "ok")); got != "fine" {
		t.Errorf("ok = %q, want fine", got)
	}
	ingNoTmp(t, place)
}

func TestIngestScriptRefusesBadArguments(t *testing.T) {
	tarBytes := ingCustomTar(t, "k a\n", map[string]string{"a": "a"})
	for _, tc := range []struct {
		name, place, token string
	}{
		{"relative place", "relative/cache", ingToken},
		{"no token", "", ""},
		{"token with a dot", "", "../x"},
		{"token in capitals", "", "ABCDEF0123456789"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			place := tc.place
			if place == "" {
				place = t.TempDir()
			}
			_, status := runSh(t, scriptEnv(t), tarBytes, IngestScript, IngestArgs(place, tc.token)...)
			if status != 2 {
				t.Fatalf("exit %d, want 2", status)
			}
			if tc.place == "" {
				ingNoTmp(t, place)
				if _, err := os.Lstat(filepath.Join(place, "a")); !os.IsNotExist(err) {
					t.Errorf("a was brought in on a refused argument: %v", err)
				}
			}
		})
	}
}

func TestIngestTokenIsSixteenHex(t *testing.T) {
	a, err := ingestToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := ingestToken()
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{a, b} {
		if len(tok) != 16 || strings.Trim(tok, "0123456789abcdef") != "" {
			t.Errorf("token %q is not 16 lowercase hex digits", tok)
		}
	}
	if a == b {
		t.Errorf("two tokens are the same: %s", a)
	}
}

// TestIngestScriptInstallsNothingFromACutStream: a stream cut before its end entry
// is not a whole cache. Cut just before end, it holds every entry but end; cut inside
// the last file's data, the tar does not extract. Either way the script exits 6,
// moves nothing into the place and removes its temporary directory. The whole stream
// is the control: it installs its entries and exits 0.
func TestIngestScriptInstallsNothingFromACutStream(t *testing.T) {
	staging := t.TempDir()
	ingWrite(t, filepath.Join(staging, "c"), "a", "first")
	ingWrite(t, filepath.Join(staging, "c"), "sub/x", strings.Repeat("x", 300))
	plan := ingPlanOf(t, staging, "c", "/p/c")
	var buf bytes.Buffer
	if err := writeIngestCacheTar(&buf, plan, 0); err != nil {
		t.Fatal(err)
	}
	// The stream ends with the end entry's 512-byte header and the 1024-byte trailer.
	whole := buf.Bytes()
	const endAndTrailer = 512 + 1024

	whole0 := t.TempDir()
	if _, status := runSh(t, scriptEnv(t), whole, IngestScript, IngestArgs(whole0, ingToken)...); status != 0 {
		t.Fatalf("the whole stream: exit %d, want 0", status)
	}
	if got := ingRead(t, filepath.Join(whole0, "a")); got != "first" {
		t.Errorf("the whole stream's a = %q, want first", got)
	}

	cuts := []struct {
		name   string
		stream []byte
	}{
		{"just before end", whole[:len(whole)-endAndTrailer]},
		{"inside the last file", whole[:len(whole)-endAndTrailer-100]},
	}
	for _, c := range cuts {
		t.Run(c.name, func(t *testing.T) {
			place := t.TempDir()
			_, status := runSh(t, scriptEnv(t), c.stream, IngestScript, IngestArgs(place, ingToken)...)
			if status != 6 {
				t.Fatalf("exit %d, want 6", status)
			}
			if ents, _ := os.ReadDir(place); len(ents) != 0 {
				t.Errorf("the place holds %d entries after a cut stream, want none", len(ents))
			}
			ingNoTmp(t, place)
		})
	}
}
