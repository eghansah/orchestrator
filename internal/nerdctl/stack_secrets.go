package nerdctl

// Per-service workload secrets for compose stacks. Each declaring service gets
// <stack>/<service>/out, a path that stays the same between placements so that
// `compose up` leaves healthy services alone.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/pkg/types"
)

func fetchedStackRoot(stack string) string {
	return filepath.Join(filepath.Dir(secretsRuntimeRoot()), "fetched-stacks", stack)
}

// secretsByService groups a stack's declarations.
func secretsByService(spec types.ComposeStackSpec) map[string][]types.ServiceSecret {
	out := map[string][]types.ServiceSecret{}
	for _, s := range spec.Secrets {
		out[s.Service] = append(out[s.Service], s)
	}
	return out
}

// PrepareStackSecrets is PrepareSecrets for a stack.
func (c *Client) PrepareStackSecrets(ctx context.Context, spec types.ComposeStackSpec, registryCABundle string) error {
	if c.fetcherImage == "" {
		return errors.New("this node has no secret-fetcher image: the orchestrator was built without it, or its local registry is disabled")
	}
	if err := c.Pull(ctx, c.fetcherImage, true); err != nil {
		return fmt.Errorf("pull secret-fetcher image: %w", err)
	}
	services, err := types.ComposeServices(spec.ComposeYAML)
	if err != nil {
		return err
	}
	for name := range secretsByService(spec) {
		svc, ok := services[name]
		if !ok {
			return fmt.Errorf("secrets declared for service %q, which the compose file does not have", name)
		}
		// ${VAR} and build: are left to compose.
		if svc.Image == "" || strings.Contains(svc.Image, "$") {
			continue
		}
		if err := c.ensureImage(ctx, svc.Image, spec.InsecureRegistry, registryCABundle); err != nil {
			return err
		}
	}
	return nil
}

// secretMount is one service's fetched directory and the files in it.
type secretMount struct {
	dir, names string
	volumes    []string
	wrap       *serviceWrap // nil unless a secret is delivered as a variable
}

// mountStackSecrets fetches the secrets of every declaring service that is not
// already running with them, and mounts each directory into its service. Files
// are replaced only once every fetch has succeeded.
func (c *Client) mountStackSecrets(ctx context.Context, workloadID, specHash string, spec types.ComposeStackSpec, composeYAML string, fetch *types.SecretFetch) (string, error) {
	declared := secretsByService(spec)
	if len(declared) == 0 {
		return composeYAML, nil
	}
	if fetch == nil {
		return "", errors.New("stack declares secrets but the placement carried no logins for them")
	}
	logins := map[string]types.SecretLogin{}
	for _, l := range fetch.Logins {
		logins[l.Service] = l
	}
	running, err := c.servicesRunningSpec(ctx, spec.Name, specHash)
	if err != nil {
		return "", err
	}

	// Before any fetch, so that a service that cannot be wrapped fails early.
	wraps, err := c.stackWraps(ctx, spec, composeYAML, declared)
	if err != nil {
		return "", err
	}
	mounts := map[string]secretMount{}
	var fresh []string // service directories with a new fetch waiting
	defer func() {
		for _, dir := range fresh {
			_ = os.RemoveAll(filepath.Join(dir, "new"))
		}
	}()
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		if _, err := types.ServiceIdentity(spec.Name, name); err != nil {
			return "", err // name also becomes a directory
		}
		serviceDir := filepath.Join(fetchedStackRoot(spec.Name), name)
		outDir := filepath.Join(serviceDir, "out")
		mount := secretMount{dir: outDir, names: secretNames(declared[name]), volumes: secretVolumes(outDir, declared[name])}
		present := secretFilesPresent(mount.dir, mount.names)
		if wrap, ok := wraps[name]; ok {
			wrap.helper = filepath.Join(serviceDir, helperSubdir, helperName)
			mount.wrap = &wrap
			present = present && fileExists(wrap.helper)
		}
		mounts[name] = mount
		if running[name] && present {
			continue
		}
		login, ok := logins[name]
		if !ok {
			return "", fmt.Errorf("service %q declares secrets but the placement carried no login for them", name)
		}
		fresh = append(fresh, serviceDir)
		if _, err := c.runFetcher(ctx, "orch-fetch-"+workloadID+"-"+name, filepath.Join(serviceDir, "new"), fetch, login, spec.SecretOwners[name], mount.wrap != nil); err != nil {
			return "", err
		}
	}
	// The previous directory is moved aside rather than deleted: a container
	// about to be replaced still has it mounted.
	for _, serviceDir := range fresh {
		out, old := filepath.Join(serviceDir, "out"), filepath.Join(serviceDir, "old")
		if err := os.RemoveAll(old); err != nil {
			return "", err
		}
		if err := os.Rename(out, old); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if err := os.Rename(filepath.Join(serviceDir, "new", "out"), out); err != nil {
			return "", err
		}
		// A container about to be replaced keeps the helper it has open.
		helper := filepath.Join(serviceDir, helperSubdir)
		if err := os.RemoveAll(helper); err != nil {
			return "", err
		}
		if mounts[filepath.Base(serviceDir)].wrap != nil {
			if err := os.Rename(filepath.Join(serviceDir, "new", helperSubdir), helper); err != nil {
				return "", err
			}
		}
	}
	return injectStackSecrets(composeYAML, specHash, mounts)
}

// servicesRunningSpec returns the services of a stack that have a running
// container whose secrets were fetched for specHash.
func (c *Client) servicesRunningSpec(ctx context.Context, stack, specHash string) (map[string]bool, error) {
	running := map[string]bool{}
	if specHash == "" {
		return running, nil
	}
	out, err := c.runStdout(ctx, "ps", "-q", "--filter", "label="+ComposeProjectLabel+"="+stack)
	if err != nil {
		return nil, err
	}
	for _, id := range strings.Fields(string(out)) {
		info, err := c.InspectContainer(ctx, id)
		if err != nil {
			continue // gone since the listing
		}
		if info.Config.Labels[secretsSpecLabel] == specHash {
			_, service, _ := composeIdentity(info.Config.Labels)
			running[service] = true
		}
	}
	return running, nil
}

// injectStackSecrets mounts each service's secrets read-only, see secretVolumes.
// Unlike the other compose rewrites it fails rather than leave the file as it
// was: a service must not start without its secrets.
func injectStackSecrets(input, specHash string, mounts map[string]secretMount) (string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(input), &doc); err != nil {
		return "", fmt.Errorf("add secret mounts: %w", err)
	}
	services, _ := doc["services"].(map[string]any)
	for name, mount := range mounts {
		svc, ok := services[name].(map[string]any)
		if !ok {
			return "", fmt.Errorf("add secret mounts: no service %q", name)
		}
		vols := svcVolumeEntries(svc)
		for _, v := range mount.volumes {
			vols = append(vols, v)
		}
		svc["volumes"] = vols
		if mount.wrap != nil {
			if err := mount.wrap.apply(svc); err != nil {
				return "", fmt.Errorf("service %q: %w", name, err)
			}
		}
		// The spec hash makes compose replace the container when the stack
		// changes, so it picks up what was just fetched.
		labels := map[string]string{secretsLabel: mount.names, secretsDirLabel: mount.dir, secretsSpecLabel: specHash}
		if existing, ok := svc["labels"].(map[string]any); ok {
			for k, v := range labels {
				existing[k] = v
			}
			continue
		}
		list := svcLabelEntries(svc)
		for _, k := range slices.Sorted(maps.Keys(labels)) {
			list = append(list, k+"="+labels[k])
		}
		svc["labels"] = list
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("add secret mounts: %w", err)
	}
	return string(out), nil
}

// checkComposeSecretFiles checks that every secret file a materialized compose
// file expects is still on tmpfs.
func checkComposeSecretFiles(composeYAML string) error {
	var doc struct {
		Services map[string]struct {
			Labels any `yaml:"labels"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil // compose will report it
	}
	for name, svc := range doc.Services {
		labels := map[string]string{}
		switch l := svc.Labels.(type) {
		case map[string]any:
			for k, v := range l {
				labels[k] = fmt.Sprint(v)
			}
		case []any:
			for _, entry := range l {
				k, v, _ := strings.Cut(fmt.Sprint(entry), "=")
				labels[k] = v
			}
		}
		if !secretFilesPresent(labels[secretsDirLabel], labels[secretsLabel]) {
			return fmt.Errorf("service %q: its secret files are gone; waiting for the stack to be placed again", name)
		}
	}
	return nil
}

// pruneStackSecrets runs after a successful up: it drops replaced directories
// and those of services that no longer declare secrets. Failures are left for
// ComposeDown, which removes everything.
func pruneStackSecrets(spec types.ComposeStackSpec) {
	root := fetchedStackRoot(spec.Name)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	declared := secretsByService(spec)
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		if len(declared[e.Name()]) == 0 {
			_ = os.RemoveAll(dir)
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, "old"))
	}
}
