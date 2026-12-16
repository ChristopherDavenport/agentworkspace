package container

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// TestStarterRefusesAReplacedBindSource: a bind source that was renamed away and
// replaced by another directory (or a link), or removed, since NewStarter would
// leave the starter's files (the first directory, held open) and the container's
// (the path, resolved again at each create) apart, so a start is refused, naming
// the path, before any container is made. An unchanged source starts as before.
func TestStarterRefusesAReplacedBindSource(t *testing.T) {
	ctx := context.Background()
	replace := map[string]func(t *testing.T, dir string){
		"renamed away and another directory put there": func(t *testing.T, dir string) {
			if err := os.Rename(dir, dir+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		// An inode freed by the removal could be the new directory's, so the
		// starter keeps the source open.
		"removed and another made": func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"replaced by a link": func(t *testing.T, dir string) {
			other := dir + ".other"
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, dir); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range replace {
		for _, which := range []string{"the work directory", "a read-only bind"} {
			for _, how := range []string{"Exec", "Start"} {
				t.Run(name+" in "+which+" by "+how, func(t *testing.T) {
					dir := resolvedTempDir(t)
					extra := resolvedTempDir(t)
					cfg := starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")})
					cfg.Mounts = append(cfg.Mounts, Mount{Source: extra, Target: "/extra", ReadOnly: true})
					src := dir
					if which != "the work directory" {
						src = extra
					}
					h := newHostDocker(t)
					s, _ := openStarter(t, h, cfg)
					cmd := workspace.Command{Args: []string{"true"}}
					if out, err := s.Exec(ctx, cmd); err != nil || out.ExitCode != 0 {
						t.Fatalf("Exec before the change = %+v, %v", out, err)
					}
					before := len(h.callsOf("create"))
					change(t, src)
					var err error
					if how == "Exec" {
						_, err = s.Exec(ctx, cmd)
					} else {
						var p workspace.Process
						if p, err = s.Start(ctx, cmd); err == nil {
							p.Close()
						}
					}
					if err == nil || !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), "replaced since the starter was made") {
						t.Errorf("%s = %v, want an error naming %s and saying it was replaced since the starter was made", how, err, src)
					}
					if n := len(h.callsOf("create")); n != before {
						t.Errorf("%d create calls after the change, want %d: nothing is made from a replaced source", n, before)
					}
					if n := h.boxCount(); n != 0 {
						t.Errorf("%d containers left", n)
					}
				})
			}
		}
	}
	t.Run("a source that is unchanged", func(t *testing.T) {
		dir := resolvedTempDir(t)
		cfg := starterConfig(dir, []string{"PATH=" + os.Getenv("PATH")})
		h := newHostDocker(t)
		s, _ := openStarter(t, h, cfg)
		// A file made in it, and the directory's own contents changed, is no
		// replacement.
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if out, err := s.Exec(ctx, workspace.Command{Args: []string{"true"}}); err != nil || out.ExitCode != 0 {
				t.Fatalf("Exec = %+v, %v", out, err)
			}
		}
	})
}

// TestStarterRefusesABindSourceReplacedWhileItStarts: docker resolves a mount's
// path at docker start, so a source is compared again right before the start and
// once the container runs: one replaced while the program is looked up is
// refused before anything runs, and one replaced during the start is refused
// with the process ended and its container removed.
func TestStarterRefusesABindSourceReplacedWhileItStarts(t *testing.T) {
	ctx := context.Background()
	for _, during := range []string{"cp", "start"} {
		for _, which := range []string{"the work directory", "a read-only bind"} {
			for _, how := range []string{"Exec", "Start"} {
				t.Run("during "+during+" in "+which+" by "+how, func(t *testing.T) {
					dir := resolvedTempDir(t)
					extra := resolvedTempDir(t)
					cfg := starterConfig(dir, hostPath())
					cfg.Mounts = append(cfg.Mounts, Mount{Source: extra, Target: "/extra", ReadOnly: true})
					src := dir
					if which != "the work directory" {
						src = extra
					}
					h := newHostDocker(t)
					s, lockDir := openStarter(t, h, cfg)
					hd := h.holdNext(during)
					// A program that is over at once, and one that must be ended.
					cmd := workspace.Command{Args: []string{"true"}}
					if how == "Start" {
						cmd.Args = []string{"sleep", "30"}
					}
					errc := make(chan error, 1)
					go func() {
						if how == "Exec" {
							_, err := s.Exec(ctx, cmd)
							errc <- err
							return
						}
						p, err := s.Start(ctx, cmd)
						if err == nil {
							p.Close()
						}
						errc <- err
					}()
					hd.arrived(t)
					if err := os.Rename(src, src+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(src, 0o755); err != nil {
						t.Fatal(err)
					}
					close(hd.release)
					var err error
					boundedly(t, 20*time.Second, how, func() { err = <-errc })
					if err == nil || !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), "replaced since the starter was made") {
						t.Errorf("%s = %v, want an error naming %s and saying it was replaced since the starter was made", how, err, src)
					}
					if n := len(h.callsOf("start")); during == "cp" && n != 0 {
						t.Errorf("%d start calls, want none: the source was replaced before the start", n)
					}
					noTrace(t, h, lockDir)
				})
			}
		}
	}
}
