package nerdctl

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// anonymousVolumeName matches the name nerdctl gives a volume it creates itself:
// for `-v /path` with no source, and for a VOLUME the image declares (postgres
// and redis do). Such a volume carries no labels, so nothing says which workload
// it belonged to once the container is gone.
var anonymousVolumeName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RemoveOption changes how a workload is removed.
type RemoveOption func(*removeOptions)

type removeOptions struct{ keepVolumes bool }

// KeepVolumes leaves the anonymous volumes of the removed containers in place.
// By default they are deleted with the workload, since nothing else can find
// them once the container is gone.
func KeepVolumes() RemoveOption { return func(o *removeOptions) { o.keepVolumes = true } }

func removeOptionsOf(opts []RemoveOption) removeOptions {
	var o removeOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// volumeWait is how long a removal waits for volumes to disappear.
var volumeWait = 10 * time.Second

// anonymousVolumesOf notes the anonymous volumes the named containers (names or
// ids) mount, to be removed with them. It has to run before the containers go:
// afterwards their mounts cannot be read, and the volumes cannot be recognised
// by anything else. A volume with labels was made on purpose (compose labels
// the named volumes it declares), and a named volume is data; neither is
// returned. It is best effort: when inspecting fails, nothing is noted and the
// removal goes ahead as before.
func (c *Client) anonymousVolumesOf(ctx context.Context, containers ...string) []string {
	if len(containers) == 0 {
		return nil
	}
	out, err := c.runStdout(ctx, append([]string{"inspect", "--type=container", "--"}, containers...)...)
	if err != nil {
		slog.Debug("nerdctl: cannot inspect containers for volumes", "err", err)
		return nil
	}
	var results []struct {
		Mounts []struct {
			Type string `json:"Type"`
			Name string `json:"Name"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &results); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var names []string
	for _, r := range results {
		for _, m := range r.Mounts {
			if m.Type != "volume" || !anonymousVolumeName.MatchString(m.Name) || seen[m.Name] {
				continue
			}
			seen[m.Name] = true
			if detail, err := c.InspectVolume(ctx, m.Name); err == nil && len(detail.Labels) == 0 {
				names = append(names, m.Name)
			}
		}
	}
	return names
}

// removeVolumes deletes volumes and waits until `volume ls` no longer lists
// them, retrying while one is still in use. It returns those still present when
// volumeWait runs out.
func (c *Client) removeVolumes(ctx context.Context, volumes []string) []string {
	remaining := volumes
	deadline := time.Now().Add(volumeWait)
	for len(remaining) > 0 {
		for _, v := range remaining {
			_, _ = c.run(ctx, "volume", "rm", "--", v)
		}
		if listed, err := c.runStdout(ctx, "volume", "ls", "-q"); err == nil {
			present := map[string]bool{}
			for _, name := range strings.Fields(string(listed)) {
				present[name] = true
			}
			var still []string
			for _, v := range remaining {
				if present[v] {
					still = append(still, v)
				}
			}
			remaining = still
		}
		if len(remaining) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return remaining
}

// settleVolumes removes the volumes noted for a removed workload and reports
// what it could not. It does not fail the removal: the container is already
// gone, so a retry could not find these volumes again, and an error would only
// turn a finished removal into a stuck one.
func (c *Client) settleVolumes(ctx context.Context, workload string, volumes []string) {
	if len(volumes) == 0 {
		return
	}
	if left := c.removeVolumes(ctx, volumes); len(left) > 0 {
		slog.Warn("nerdctl: anonymous volumes of a removed workload are still present; remove them with nerdctl volume rm",
			"workload", workload, "volumes", left)
		return
	}
	slog.Info("nerdctl: removed the anonymous volumes of a removed workload", "workload", workload, "volumes", len(volumes))
}

// removeContainerAndVolumes is removeContainer for a workload someone asked to
// remove: it also deletes the anonymous volumes the container created, unless
// the caller keeps them. The mesh migration calls removeContainer directly,
// because that container is placed again and its volume is not this removal's
// to delete.
func (c *Client) removeContainerAndVolumes(ctx context.Context, name string, opts ...RemoveOption) error {
	var volumes []string
	if !removeOptionsOf(opts).keepVolumes {
		volumes = c.anonymousVolumesOf(ctx, name)
	}
	if err := c.removeContainer(ctx, name); err != nil {
		return err
	}
	c.settleVolumes(ctx, name, volumes)
	return nil
}
