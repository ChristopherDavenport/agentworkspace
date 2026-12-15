package checkout

// rw mode on kata. Kata's file share truncates a file that is bind-mounted over
// an existing file, or over a path that is not there, when that file lies inside
// a writable bind mount of a host directory: the host file is emptied when the
// container starts (measured on kata 4.2.0, runtime-rs, over virtio-fs). runsc and
// runc keep it, and so does a directory over a directory, or a file under a
// read-only parent. rw mode mounts generated .git files and read-only paths over
// the person's files inside the writable location, so on kata it would empty
// them. It is refused before anything is written. The design is docs/checkout.md,
// "rw mode".

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// isKataRuntime says whether a runtime is Kata Containers: its docker name's
// RuntimeFamily is kata (kata, kata-qemu, io.containerd.kata.v2, and so on).
func isKataRuntime(rt agentworkspace.Runtime) bool {
	return agentworkspace.RuntimeFamily(string(rt)) == agentworkspace.RuntimeKata
}

// containerRuntime is the runtime a place's runtime name runs with: the family
// container takes, and the docker name the container is run under, which is ""
// when the name is the family itself.
func containerRuntime(rt agentworkspace.Runtime) (container.Runtime, string) {
	family := container.Runtime(agentworkspace.RuntimeFamily(string(rt)))
	if string(rt) == string(family) {
		return family, ""
	}
	return family, string(rt)
}

// kataFileOverFile is the first mount, in mounts order, that would empty a host
// file on kata, and whether there is one. Such a mount is not a volume, its source
// is a regular file, and its target is a regular file or is missing on the host.
// It lies inside a writable mount of a host directory: a bind that is not
// read-only, not a volume, whose source is a directory and whose target is a
// strict ancestor of the file's target. The kinds are read with Lstat, so the
// result is about what is on disk now. On any runtime but kata it finds nothing.
func kataFileOverFile(mounts []container.Mount, isKata bool) (string, bool) {
	if !isKata {
		return "", false
	}
	for _, f := range mounts {
		if f.Volume || !isRegularFile(f.Source) || !isFileOrMissing(f.Target) {
			continue
		}
		for _, w := range mounts {
			if w.Volume || w.ReadOnly || !isDirectory(w.Source) {
				continue
			}
			if holds(w.Target, f.Target) {
				return f.Target, true
			}
		}
	}
	return "", false
}

// isRegularFile says whether p is a regular file, not through a link.
func isRegularFile(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode().IsRegular()
}

// isDirectory says whether p is a directory, not through a link.
func isDirectory(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// isFileOrMissing says whether p is a regular file or is not there at all.
func isFileOrMissing(p string) bool {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return err == nil && fi.Mode().IsRegular()
}

// holds says whether child lies strictly under parent, both clean absolute paths.
func holds(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// rwKataCheck refuses rw mode on kata when the place's mounts would empty a
// host file (kataFileOverFile). It runs before Make writes anything, so the
// mounts it checks are the ones makeRW binds, but the generated .git files and
// the covered git directories do not exist yet. Each stands in for the person's
// own path of the same kind: a .git file for a generated file, a .git directory
// for a covered repository's git directory. The check reads kinds only, so it
// gives the same answer over the mounts as made.
func rwKataCheck(location string, plan RWPlan, files []rwFile, runtime agentworkspace.Runtime) error {
	if !isKataRuntime(runtime) {
		return nil
	}
	at := func(p string) string { return filepath.Join(location, filepath.FromSlash(p)) }
	mounts := []container.Mount{{Source: location, Target: location}}
	for _, p := range plan.MountPoints {
		mounts = append(mounts, container.Mount{Source: at(p), Target: at(p)})
	}
	for _, c := range plan.Covered {
		mounts = append(mounts, container.Mount{Source: at(c), Target: at(c)})
	}
	for _, f := range files {
		gf := at(f.entry.Path)
		mounts = append(mounts, container.Mount{Source: gf, Target: gf, ReadOnly: true})
	}
	for _, p := range plan.ReadOnly {
		mounts = append(mounts, container.Mount{Source: at(p), Target: at(p), ReadOnly: true})
	}
	if target, bad := kataFileOverFile(mounts, true); bad {
		return fmt.Errorf("checkout: rw mode on kata would empty %q: kata truncates a file mounted over a file in a writable directory; use runsc, or clone mode", target)
	}
	return nil
}
