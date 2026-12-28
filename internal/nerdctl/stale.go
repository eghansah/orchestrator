package nerdctl

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// staleContainer matches the failures to start a container that no retry can
// clear: runtime state left behind by a shim that is gone, or files nerdctl
// wrote under a data root it no longer uses.
var staleContainer = regexp.MustCompile(`(?i)container with given ID already exists|(log-config\.json|etchosts|hostname|resolv\.conf)[^\n]*no such file or directory`)

var procDir = "/proc"

// processesOf returns the processes in the control group of the container id,
// which for a container that is not running are orphans of its old shim.
func processesOf(id string) []int {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procDir, e.Name(), "cgroup"))
		if err == nil && bytes.Contains(data, []byte(id)) {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// removeStale removes a stopped container that cannot be started, so that it
// can be created again. It refuses, saying what to do, when that could corrupt
// or hide data: processes of the container are still running, or it has
// anonymous volumes that a new container would not get.
func (c *Client) removeStale(ctx context.Context, name string, startErr error) error {
	info, err := c.InspectContainer(ctx, name)
	if err != nil {
		return fmt.Errorf("%w; cannot inspect it to recreate it: %v", startErr, err)
	}
	if info.State.Running {
		return startErr
	}
	if pids := processesOf(info.ID); info.ID != "" && len(pids) > 0 {
		return fmt.Errorf("container %s needs action: it cannot start and processes %v from its earlier run are still running; "+
			"stop them (kill PID), and it is recreated on the next retry: %w", name, pids, startErr)
	}
	if volumes := c.anonymousDataOf(ctx, info); len(volumes) > 0 {
		return fmt.Errorf("container %s needs action: it cannot start, and recreating it would leave behind the data in its "+
			"anonymous volumes (%s); copy what you need (look in ~/.local/share/nerdctl/*/volumes/%s/), then run: nerdctl -n %s rm -f %s: %w",
			name, strings.Join(volumes, ", "), c.namespace, c.namespace, name, startErr)
	}
	slog.Warn("nerdctl: recreating a container that cannot start", "name", name, "err", startErr)
	if _, err := c.run(ctx, "rm", "-f", "--", name); err != nil {
		return fmt.Errorf("container %s needs action: it cannot start and could not be removed: %v: %w", name, err, startErr)
	}
	return nil
}

// anonymousDataOf names the anonymous volumes of a container that may hold
// data. Unlike anonymousVolumesOf, which picks volumes to delete and so wants
// proof, this counts one that cannot be looked up: after the data root has
// moved, the volume is still on disk under the old one.
func (c *Client) anonymousDataOf(ctx context.Context, info *ContainerInspectResult) []string {
	var names []string
	for _, m := range info.Mounts {
		if m.Type != "volume" || !anonymousVolumeName.MatchString(m.Name) {
			continue
		}
		if detail, err := c.InspectVolume(ctx, m.Name); err == nil && len(detail.Labels) > 0 {
			continue // made on purpose, not by the container
		}
		names = append(names, m.Name)
	}
	return names
}

// removeStaleServices removes the stopped containers of a stack that upErr is
// about, and reports whether compose is worth running again.
func (c *Client) removeStaleServices(ctx context.Context, project string, upErr error) (bool, error) {
	if !staleContainer.MatchString(upErr.Error()) {
		return false, upErr
	}
	removed := false
	for _, name := range c.stackContainerNames(ctx, project) {
		info, err := c.InspectContainer(ctx, name)
		if err != nil || info.State.Running {
			continue
		}
		if err := c.removeStale(ctx, name, upErr); err != nil {
			return false, err
		}
		removed = true
	}
	if !removed {
		return false, upErr
	}
	return true, nil
}
