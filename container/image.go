package container

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// imageID is the content id docker gives an image: "sha256:" and 64 lowercase
// hex digits.
var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ImageEnv is the environment the image sets for its processes: its own ENV,
// as docker image inspect reports it, each entry NAME=value. It is nil when
// the image sets none. Docker applies that ENV to every container made from
// the image, whether or not the caller asks; Config.Env adds to it, and a
// name Config.Env sets takes Config.Env's value. ImageEnv is for a caller that
// wants to see the variables, to record them or to know PATH, say. It does
// not change any container. The image must already be on the docker host:
// ImageEnv does not pull it. d is the docker CLI when it is nil.
func ImageEnv(ctx context.Context, d Docker, image string) ([]string, error) {
	if err := checkImage(image); err != nil {
		return nil, err
	}
	out, err := dockerOutput(ctx, orCLI(d), []string{"image", "inspect", "--format", "{{json .Config.Env}}", image}, nil)
	if err != nil {
		return nil, fmt.Errorf("container: image %q environment: %w", image, err)
	}
	var env []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &env); err != nil {
		return nil, fmt.Errorf("container: image %q environment is not a list of strings: %w", image, err)
	}
	for _, e := range env {
		if !envEntryValid(e) {
			return nil, fmt.Errorf("container: image %q environment entry %q is not NAME=value", image, e)
		}
	}
	return env, nil
}

// ImageDigest is the content id of the image: the sha256 digest docker gives
// it, which is what a workspace descriptor records as its ref. A reference
// such as a tag names an image that can be moved to another; the id does not
// change with the tag. It refuses output that is not "sha256:" and 64 lowercase
// hex digits. The image must already be on the docker host: ImageDigest does
// not pull it. d is the docker CLI when it is nil.
func ImageDigest(ctx context.Context, d Docker, image string) (string, error) {
	if err := checkImage(image); err != nil {
		return "", err
	}
	out, err := dockerOutput(ctx, orCLI(d), []string{"image", "inspect", "--format", "{{.Id}}", image}, nil)
	if err != nil {
		return "", fmt.Errorf("container: image %q id: %w", image, err)
	}
	id := strings.TrimSpace(string(out))
	if !imageID.MatchString(id) {
		return "", fmt.Errorf("container: image %q id %q is not sha256: and 64 lowercase hex digits", image, id)
	}
	return id, nil
}

// contentID is docker's output naming an image's content id, checked as
// sha256: and 64 lowercase hex digits.
func contentID(out []byte) (string, error) {
	id := strings.TrimSpace(string(out))
	if !imageID.MatchString(id) {
		return "", fmt.Errorf("image id %q is not sha256: and 64 lowercase hex digits", id)
	}
	return id, nil
}

// checkImage refuses an image reference docker would take as an option, or
// as nothing, so the inspect command never names an option.
func checkImage(image string) error {
	if !token.MatchString(image) {
		return fmt.Errorf("container: image %q is not an image reference", image)
	}
	return nil
}

// orCLI is d, or the docker CLI when d is nil, as New's default is.
func orCLI(d Docker) Docker {
	if d == nil {
		return CLI{}
	}
	return d
}
