package checkout

// The overlay volumes of a place. Each lower directory the place is not
// cloned from (the Location, when it is not a repository, and each ignored
// directory of a clone) is an overlay volume of its own: what the place
// writes goes to the volume's upper directory on the host, and the lower is
// seen through it. The volumes are made and removed here, through the
// container package's Docker seam. It is a port of dax's internal/box
// overlay.go (#283).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// checkoutLabel is the label every overlay volume carries, with the place's
// id as its value. RemoveOverlays lists a place's volumes by it.
const checkoutLabel = "agentworkspace.checkout"

// metacopyFile is where the kernel shows that overlay has the metacopy
// option: it exists where the option does. A variable, so a test can point
// it at a file of its own.
var metacopyFile = "/sys/module/overlay/parameters/metacopy"

// runDocker runs the docker command args through d, with stdin when it is not
// nil, and returns what docker printed to standard output. A command that
// could not run, or that exited with a code other than 0, is an error naming
// its subcommand and the last line of its standard error.
func runDocker(ctx context.Context, d container.Docker, stdin io.Reader, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	exit, err := d.Run(ctx, args, stdin, &stdout, &stderr)
	if err != nil {
		return nil, fmt.Errorf("checkout: docker %s: %w", args[0], err)
	}
	if exit != 0 {
		return nil, fmt.Errorf("checkout: docker %s: exit status %d: %s", args[0], exit, lastLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// lastLine is the last non-blank line of s, with its terminal escapes and
// control characters removed, or "" when s has none.
func lastLine(s string) string {
	var last string
	for _, line := range strings.Split(cleanText(s), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			last = t
		}
	}
	return last
}

// CheckOverlayHost refuses a place on a docker that cannot mount an overlay
// for it: dockerd must run as root on this machine, which rootless docker and
// Docker Desktop's VM do not.
func CheckOverlayHost(ctx context.Context, d container.Docker) error {
	out, err := runDocker(ctx, d, nil, "info", "--format", "{{json .}}")
	if err != nil {
		return err
	}
	var info struct {
		SecurityOptions []string
		OperatingSystem string
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("checkout: docker info: %w", err)
	}
	const need = "checkout: a place with overlays needs dockerd running as root on this machine"
	for _, opt := range info.SecurityOptions {
		if strings.Contains(opt, "name=rootless") {
			return fmt.Errorf("%s; this docker runs rootless (%s)", need, opt)
		}
	}
	if strings.Contains(info.OperatingSystem, "Docker Desktop") {
		return fmt.Errorf("%s; this docker is Docker Desktop's VM", need)
	}
	return nil
}

// CheckOverlayPath refuses a path an overlay cannot name: one that is not
// absolute, or that holds ':' or ',', which neither docker's -v nor overlay's
// options can carry, or '\', which overlay's options read as an escape.
func CheckOverlayPath(p string) error {
	if !filepath.IsAbs(p) {
		return fmt.Errorf("checkout: overlay path %q is not absolute", p)
	}
	if strings.ContainsAny(p, `:,\`) {
		return fmt.Errorf(`checkout: overlay path %q holds ':', ',' or '\'; neither docker's -v nor overlay's options can carry it`, p)
	}
	return nil
}

// Overlay is an overlay volume: its lower directory is the host's, and what
// the place writes goes to Upper, with Work as overlay's scratch.
type Overlay struct {
	// Volume is the volume's name.
	Volume string `json:"volume"`
	// Lower is the host directory the overlay shows.
	Lower string `json:"lower"`
	// Upper is the host directory the place's writes go to.
	Upper string `json:"upper"`
	// Work is overlay's scratch directory on the host.
	Work string `json:"work"`
}

// MakeOverlay makes the place id's overlay number n: a local volume of type
// overlay over lower, its upper and work directories under dir in dir/<n>.
// The volume is named name-ov-<n>, where name is the place's container name,
// and it carries the place's label. lower must be a directory that
// container.CheckSource allows, which refuses one under lockDir, and it is
// checked before any volume is made.
func MakeOverlay(ctx context.Context, d container.Docker, lockDir, id, name, lower, dir string, n int) (Overlay, error) {
	return makeOverlay(ctx, d, lockDir, id, name, lower, dir, n, metacopy())
}

// makeOverlay is MakeOverlay with its metacopy option given: a cache's overlay is
// made without it, the place's own are made with it where the kernel has it.
// above are further lower directories over lower, the first on top.
func makeOverlay(ctx context.Context, d container.Docker, lockDir, id, name, lower, dir string, n int, withMetacopy bool, above ...string) (Overlay, error) {
	lowers := append(slices.Clone(above), lower)
	for _, p := range append(slices.Clone(lowers), dir) {
		if err := CheckOverlayPath(p); err != nil {
			return Overlay{}, err
		}
	}
	for _, p := range lowers {
		if err := container.CheckSource(ctx, p, lockDir); err != nil {
			return Overlay{}, fmt.Errorf("checkout: overlay lower %s: %w", p, err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			return Overlay{}, fmt.Errorf("checkout: overlay lower directory %s: %w", p, err)
		}
		if !fi.IsDir() {
			return Overlay{}, fmt.Errorf("checkout: overlay lower %s is not a directory", p)
		}
	}
	sub := filepath.Join(dir, strconv.Itoa(n))
	ov := Overlay{
		Volume: name + "-ov-" + strconv.Itoa(n),
		Lower:  lower,
		Upper:  filepath.Join(sub, "upper"),
		Work:   filepath.Join(sub, "work"),
	}
	for _, p := range []string{ov.Upper, ov.Work} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return Overlay{}, fmt.Errorf("checkout: overlay directory: %w", err)
		}
	}
	// Overlay takes several lower directories as one lowerdir, ':' between them,
	// which is why no path of one may hold it (CheckOverlayPath).
	opts := "lowerdir=" + strings.Join(lowers, ":") + ",upperdir=" + ov.Upper + ",workdir=" + ov.Work
	if withMetacopy {
		opts += ",metacopy=on"
	}
	args := []string{
		"volume", "create", "--driver", "local",
		"--opt", "type=overlay", "--opt", "device=overlay", "--opt", "o=" + opts,
		"--label", checkoutLabel + "=" + id, ov.Volume,
	}
	if _, err := runDocker(ctx, d, nil, args...); err != nil {
		return Overlay{}, fmt.Errorf("checkout: overlay volume %s: %w", ov.Volume, err)
	}
	return ov, nil
}

// metacopy reports whether the kernel has overlay's metacopy option.
func metacopy() bool {
	_, err := os.Stat(metacopyFile)
	return err == nil
}

// RemoveOverlays removes the place id's overlay volumes, which are the
// volumes named name-ov-<n> that carry its label, and then empties and
// removes dir, the directory that holds their upper and work directories.
// Overlay leaves work owned by root, so dir is emptied through a container of
// image. Each step's error is collected, not the first returned, so a later
// call can retry what is left; a dir whose wipe failed is kept for that
// retry. An empty dir means there is none to remove. Only volumes whose names
// start with name-ov- are removed, so another place's volumes are never
// touched.
func RemoveOverlays(ctx context.Context, d container.Docker, id, name, image, dir string) error {
	if dir != "" {
		if err := CheckOverlayPath(dir); err != nil {
			return err
		}
	}
	var errs []error
	out, err := runDocker(ctx, d, nil, "volume", "ls", "-q", "--filter", "label="+checkoutLabel+"="+id)
	if err != nil {
		errs = append(errs, fmt.Errorf("checkout: list overlay volumes: %w", err))
	}
	prefix := name + "-ov-"
	for _, vol := range strings.Fields(string(out)) {
		if !strings.HasPrefix(vol, prefix) {
			continue
		}
		if _, err := runDocker(ctx, d, nil, "volume", "rm", "-f", vol); err != nil {
			errs = append(errs, fmt.Errorf("checkout: remove overlay volume %s: %w", vol, err))
		}
	}
	if dir != "" {
		if err := wipeOverlayDir(ctx, d, image, dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// wipeOverlayDir empties dir through a container of image, then removes it.
// The container runs the image's sh as root with no network, a read-only root
// filesystem, no new privileges and only the capabilities that let root remove
// files it does not own (DAC_OVERRIDE and FOWNER). A dir that does not exist is
// nothing to do. A failed wipe returns its error and leaves dir for a later call.
func wipeOverlayDir(ctx context.Context, d container.Docker, image, dir string) error {
	_, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checkout: overlay directory %s: %w", dir, err)
	}
	if _, err := runDocker(ctx, d, nil, "run", "--rm", "--user", "0:0", "--network", "none",
		"--entrypoint", "sh", "--read-only", "--security-opt", "no-new-privileges",
		"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
		"-v", dir+":/s", image, "-c", "rm -rf /s/* /s/.[!.]* /s/..?*"); err != nil {
		return fmt.Errorf("checkout: empty overlay directory %s: %w", dir, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("checkout: remove overlay directory %s: %w", dir, err)
	}
	return nil
}
