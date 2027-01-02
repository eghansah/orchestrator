package nerdctl

// Secrets delivered as environment variables. The values never reach nerdctl:
// the container starts a helper that reads the mounted files, sets the
// variables and becomes the image's own command. The helper is the
// secret-fetcher binary under another name; the fetcher run copies it out.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	helperName   = "envexec" // must match cmd/secret-fetcher
	helperSubdir = "helper"  // under fetchedRoot
	helperMount  = "/.orchestrator/" + helperName
	// envWrapFlags is how many arguments wrapForEnvSecrets adds before the
	// image.
	envWrapFlags = 4
)

// withHelper adds to the fetcher's `nerdctl run` the copying of the helper
// into dir.
func withHelper(args []string, image, dir string) []string {
	i := slices.Index(args, image)
	return slices.Concat(args[:i], []string{"-v", dir + ":/run/helper"}, args[i:], []string{"-install-helper", "/run/helper"})
}

type imageCommand struct {
	Entrypoint []string
	Cmd        []string
}

// imageCommand returns what image, already pulled, runs by default.
func (c *Client) imageCommand(ctx context.Context, image string) (imageCommand, error) {
	ref := image
	if local, ok := c.localImage(ctx, image); ok {
		ref = local
	}
	out, err := c.run(ctx, "image", "inspect", "--format", "{{json .Config}}", "--", ref)
	if err != nil {
		return imageCommand{}, fmt.Errorf("inspect %s: %w", image, err)
	}
	var cmd imageCommand
	if err := json.Unmarshal(out, &cmd); err != nil {
		return imageCommand{}, fmt.Errorf("inspect %s: %w", image, err)
	}
	return cmd, nil
}

// wrapForEnvSecrets changes the `nerdctl run` arguments, with the image at
// imageIdx, so that the helper starts the container's command.
func wrapForEnvSecrets(args []string, imageIdx int, helper string, image imageCommand, spec types.ContainerSpec) ([]string, error) {
	// As without the helper: a command of our own replaces the image's Cmd and
	// keeps its Entrypoint.
	command := image.Cmd
	if len(spec.Command) > 0 {
		command = spec.Command
	}
	command = slices.Concat(image.Entrypoint, command)
	if len(command) == 0 {
		return nil, errors.New("the image names no command to run; give one to deliver secrets as environment variables")
	}
	var tail []string
	for _, s := range spec.Secrets {
		if s.Env != "" {
			tail = append(tail, s.Env+"="+path.Join("/run/secrets", s.Name))
		}
	}
	tail = append(append(tail, "--"), command...)
	flags := []string{"-v", helper + ":" + helperMount + ":ro", "--entrypoint", helperMount}
	return slices.Concat(args[:imageIdx], flags, []string{args[imageIdx]}, tail), nil
}
