package nerdctl

// Node side of per-service workload secrets: run secret-fetcher in its own
// short-lived container, then give the app the resulting directory read-only.
// See docs/workload-secrets-design.md.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

// A container's labels name its fetched secret files and their directory, so a
// start can check they are still there. Stack services also record the spec
// they were fetched for.
const (
	secretsLabel     = "orchestrator.secrets"
	secretsDirLabel  = "orchestrator.secrets-dir"
	secretsSpecLabel = "orchestrator.secrets-spec"
)

// SetFetcherImage sets the image that runs secret-fetcher on this node.
func (c *Client) SetFetcherImage(image string) { c.fetcherImage = image }

// fetchedRoot holds one directory per container on tmpfs: "out" is mounted
// into the app, "creds" exists only while the fetcher runs.
func fetchedRoot(container string) string {
	return filepath.Join(filepath.Dir(secretsRuntimeRoot()), "fetched", container)
}

// PrepareSecrets does what must happen before a one-time credential is minted:
// pull both images.
func (c *Client) PrepareSecrets(ctx context.Context, spec types.ContainerSpec, registryCABundle string) error {
	if c.fetcherImage == "" {
		return errors.New("this node has no secret-fetcher image: the orchestrator was built without it, or its local registry is disabled")
	}
	if err := c.Pull(ctx, c.fetcherImage, true); err != nil {
		return fmt.Errorf("pull secret-fetcher image: %w", err)
	}
	return c.ensureImage(ctx, spec.Image, spec.InsecureRegistry, registryCABundle)
}

// localImage returns what to inspect image as, if this node already has it.
// `nerdctl load` keeps the name in an archive as written, and `image inspect`
// cannot find one stored without a registry ("app:v1"), though `run` can. Such
// an image is inspected by its ID.
func (c *Client) localImage(ctx context.Context, image string) (string, bool) {
	if _, err := c.run(ctx, "image", "inspect", "--", image); err == nil {
		return image, true
	}
	name := image
	if !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	out, err := c.run(ctx, "images", "--format", "{{json .}}")
	if err != nil {
		return "", false
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		var stored struct{ ID, Name string }
		if json.Unmarshal(line, &stored) == nil && stored.Name == name && stored.ID != "" {
			return stored.ID, true
		}
	}
	return "", false
}

func (c *Client) ensureImage(ctx context.Context, image string, insecure bool, registryCABundle string) error {
	if _, ok := c.localImage(ctx, image); ok {
		return nil
	}
	hostsDir := ""
	if host := registryHost(image); host != "" {
		dir, err := c.materializeRegistryCA([]string{host}, registryCABundle)
		if err != nil {
			slog.Error("nerdctl: materialize registry CA failed", "host", host, "err", err)
		} else {
			hostsDir = dir
		}
	}
	if _, err := c.exec(ctx, insecure || isLocalhostImage(image), hostsDir, "pull", image); err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	return nil
}

// fetchSecrets runs the fetcher for one container and returns the directory to
// mount at /run/secrets.
func (c *Client) fetchSecrets(ctx context.Context, workloadID string, spec types.ContainerSpec, fetch *types.SecretFetch) (string, error) {
	if fetch == nil || len(fetch.Logins) != 1 {
		return "", errors.New("container declares secrets but the placement carried no login for them")
	}
	return c.runFetcher(ctx, "orch-fetch-"+workloadID, fetchedRoot(spec.Name), fetch, fetch.Logins[0], spec.SecretOwners[""], types.EnvSecrets(spec.Secrets))
}

// runFetcher fills root/out with one service's secrets, replacing root.
func (c *Client) runFetcher(ctx context.Context, name, root string, fetch *types.SecretFetch, login types.SecretLogin, owner string, helper bool) (outDir string, err error) {
	if c.fetcherImage == "" {
		return "", errors.New("this node has no secret-fetcher image")
	}
	if err := os.RemoveAll(root); err != nil {
		return "", fmt.Errorf("clear %s: %w", root, err)
	}
	if err := verifyTmpfs(root); err != nil {
		return "", err
	}
	args := fetcherArgs(name, c.fetcherImage, filepath.Join(root, "creds"), filepath.Join(root, "out"), fetch, login)
	if owner != "" {
		uid, gid, err := types.ParseSecretOwner(owner)
		if err != nil {
			return "", err
		}
		args = append(args, "-uid", strconv.Itoa(uid), "-gid", strconv.Itoa(gid))
	}
	outDir, credsDir := filepath.Join(root, "out"), filepath.Join(root, "creds")
	dirs := []string{outDir, credsDir}
	if helper {
		helperDir := filepath.Join(root, helperSubdir)
		args = withHelper(args, c.fetcherImage, helperDir)
		dirs = append(dirs, helperDir)
	}
	defer func() {
		_ = os.RemoveAll(credsDir)
		if err != nil {
			_ = os.RemoveAll(root)
		}
	}()
	for _, dir := range dirs {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", err
		}
	}
	for file, value := range map[string]string{"role_id": login.RoleID, "wrap_token": login.WrapToken, "ca.pem": fetch.CABundle} {
		if err := os.WriteFile(filepath.Join(credsDir, file), []byte(value), 0o400); err != nil {
			return "", err
		}
	}

	_, _ = c.run(ctx, "rm", "-f", "--", name) // left over from an interrupted start
	if _, err := c.run(ctx, args...); err != nil {
		return "", fmt.Errorf("fetch secrets for %s: %w", login.Identity, err)
	}
	return outDir, nil
}

// fetcherArgs builds the fetcher's `nerdctl run`. Credentials travel only in
// files: arguments and environment are visible to `nerdctl inspect`.
func fetcherArgs(name, image, credsDir, outDir string, fetch *types.SecretFetch, login types.SecretLogin) []string {
	return []string{
		"run", "--rm", "--name", name, "--pull", "never",
		"--user", "0:0", "--read-only",
		"--cap-drop", "ALL", "--cap-add", "CHOWN",
		"--security-opt", "no-new-privileges",
		"-v", credsDir + ":/run/fetcher",
		"-v", outDir + ":/run/secrets",
		image,
		"-addr", fetch.Address,
		"-ca", "/run/fetcher/ca.pem",
		"-auth-mount", types.WorkloadAuthMount,
		"-kv-mount", fetch.KVMount,
		"-service", login.Identity,
		"-require", strings.Join(login.Require, ","),
	}
}

// secretVolumes returns the bind mounts that expose a fetched directory. The
// whole directory goes to /run/secrets when any secret uses the default path;
// a secret with a target gets just its own file there.
func secretVolumes(dir string, secrets []types.ServiceSecret) []string {
	var out []string
	if slices.ContainsFunc(secrets, func(s types.ServiceSecret) bool { return s.Target == "" }) {
		out = append(out, dir+":/run/secrets:ro")
	}
	for _, s := range secrets {
		if s.Target != "" {
			out = append(out, filepath.Join(dir, s.Name)+":"+s.Target+":ro")
		}
	}
	return out
}

func secretNames(secrets []types.ServiceSecret) string {
	names := make([]string, len(secrets))
	for i, s := range secrets {
		names[i] = s.Name
	}
	return strings.Join(names, ",")
}

// checkFetchedSecrets refuses to start a container whose secret files are gone,
// as after a reboot: it would run with an empty /run/secrets. Only placement
// can fetch them again.
func (c *Client) checkFetchedSecrets(ctx context.Context, container string) error {
	existing, err := c.InspectContainer(ctx, container)
	if err != nil {
		return nil // let the start report why
	}
	labels := existing.Config.Labels
	if !secretFilesPresent(labels[secretsDirLabel], labels[secretsLabel]) {
		return fmt.Errorf("cannot start %s: its secret files are gone (after a reboot, for example); redeploy it to fetch them again", container)
	}
	return nil
}

// secretFilesPresent reports whether every comma-separated name exists in dir.
// No names means there is nothing to miss.
func secretFilesPresent(dir, names string) bool {
	if names == "" {
		return true
	}
	for _, name := range strings.Split(names, ",") {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}
