package nerdctl

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/pkg/types"
)

// rootlessSocket is where rootless containerd listens inside RootlessKit's
// namespaces, which is where nerdctl runs.
//
// nerdctl names its data root after a hash of the socket path it is given,
// with symlinks resolved inside those namespaces. There $XDG_RUNTIME_DIR is
// reached through /run/.ro<random>, made anew each time RootlessKit starts, so
// passing the host's path gave a new, empty data root (and empty named
// volumes) after every containerd restart. This path has no symlinks in it.
const rootlessSocket = "/run/containerd/containerd.sock"

// stableAddress replaces the host-side path of the rootless containerd socket
// with rootlessSocket. Any other address is returned unchanged.
func stableAddress(address string) string {
	if os.Geteuid() == 0 {
		return address
	}
	path := strings.TrimPrefix(address, "unix://")
	for _, dir := range []string{os.Getenv("XDG_RUNTIME_DIR"), fmt.Sprintf("/run/user/%d", os.Getuid())} {
		if dir == "" || path != filepath.Join(dir, "containerd", "containerd.sock") {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "containerd-rootless", "child_pid")); err == nil {
			return rootlessSocket
		}
	}
	return address
}

func addressHash(address string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(address)))[:8]
}

// VolumeCopies is a named volume that has data under a data root other than
// the one in use.
type VolumeCopies struct {
	Name    string
	Current string   // where the volume is, or would be, in the data root in use
	Others  []string // directories holding data for it under other roots
	// Missing means the data root in use has no data for the volume, so a
	// workload started now would get an empty one.
	Missing bool
}

// Error says what is wrong and how to put it right.
func (v VolumeCopies) Error(namespace string) string {
	return fmt.Sprintf("volume %q has its data in %s, not in the data root in use (%s): starting now would give an empty volume. "+
		"Stop what uses it, then run: nerdctl -n %s volume rm %s (if it exists); mkdir -p %s; mv %s %s "+
		"(if you want an empty volume instead, move the old copy elsewhere)",
		v.Name, strings.Join(v.Others, " and "), v.Current,
		namespace, v.Name, filepath.Dir(v.Current), v.Others[0], v.Current)
}

// StrandedVolumes lists this namespace's named volumes that have data under
// another data root, as clusters have that passed the socket's host path.
func (c *Client) StrandedVolumes() ([]VolumeCopies, error) {
	if c.address != rootlessSocket {
		return nil, nil
	}
	root, err := nerdctlDataRoot()
	if err != nil {
		return nil, err
	}
	return strandedVolumes(root, addressHash(c.address), c.namespace)
}

func strandedVolumes(root, current, namespace string) ([]VolumeCopies, error) {
	stores, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	others := map[string][]string{}
	for _, store := range stores {
		if !store.IsDir() || store.Name() == current {
			continue
		}
		dir := filepath.Join(root, store.Name(), "volumes", namespace)
		volumes, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, v := range volumes {
			// An anonymous volume belongs to one container and is not reused.
			if anonymousVolumeName.MatchString(v.Name()) || !hasData(filepath.Join(dir, v.Name())) {
				continue
			}
			others[v.Name()] = append(others[v.Name()], filepath.Join(dir, v.Name()))
		}
	}
	var out []VolumeCopies
	for name, dirs := range others {
		slices.Sort(dirs)
		cur := filepath.Join(root, current, "volumes", namespace, name)
		out = append(out, VolumeCopies{Name: name, Current: cur, Others: dirs, Missing: !hasData(cur)})
	}
	slices.SortFunc(out, func(a, b VolumeCopies) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// hasData reports whether the volume at dir holds anything. A volume an image
// has taken ownership of may be unreadable from outside the user namespace;
// that counts as data.
func hasData(dir string) bool {
	entries, err := os.ReadDir(filepath.Join(dir, "_data"))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || len(entries) > 0
}

// checkVolumes refuses to start a workload that would get an empty volume
// while its data is under another data root.
func (c *Client) checkVolumes(names []string) error {
	if len(names) == 0 {
		return nil
	}
	stranded, err := c.StrandedVolumes()
	if err != nil {
		return fmt.Errorf("cannot check where the workload's volumes are: %w", err)
	}
	for _, v := range stranded {
		if v.Missing && slices.Contains(names, v.Name) {
			return errors.New(v.Error(c.namespace))
		}
	}
	return nil
}

// checkVolumesOf is checkVolumes for the named volumes an existing container mounts.
func (c *Client) checkVolumesOf(ctx context.Context, container string) error {
	if c.address != rootlessSocket {
		return nil
	}
	out, err := c.runStdout(ctx, "inspect", "--type=container", "--", container)
	if err != nil {
		return fmt.Errorf("cannot inspect %s for its volumes: %w", container, err)
	}
	var results []struct {
		Mounts []struct {
			Type string `json:"Type"`
			Name string `json:"Name"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal(out, &results); err != nil {
		return fmt.Errorf("decode container inspect: %w", err)
	}
	var names []string
	for _, r := range results {
		for _, m := range r.Mounts {
			if m.Type == "volume" && m.Name != "" {
				names = append(names, m.Name)
			}
		}
	}
	return c.checkVolumes(names)
}

// namedVolumes returns the named volumes a container spec mounts.
func namedVolumes(spec types.ContainerSpec) []string {
	var out []string
	for _, v := range spec.Volumes {
		if v.EffectiveType() == types.VolumeTypeBind && v.Source != "" && !strings.ContainsAny(v.Source[:1], "/.~") {
			out = append(out, v.Source)
		}
	}
	return out
}

// composeVolumes returns the names nerdctl gives the volumes a compose file
// declares. A file that cannot be read is left for compose to report.
func composeVolumes(project, composeYAML string) []string {
	var doc struct {
		Volumes map[string]*struct {
			Name     string `yaml:"name"`
			External any    `yaml:"external"`
		} `yaml:"volumes"`
	}
	if yaml.Unmarshal([]byte(composeYAML), &doc) != nil {
		return nil
	}
	var out []string
	for key, v := range doc.Volumes {
		switch {
		case v != nil && v.Name != "":
			out = append(out, v.Name)
		case v != nil && v.External != nil && v.External != false:
			out = append(out, key)
		default:
			out = append(out, project+"_"+key)
		}
	}
	return out
}
