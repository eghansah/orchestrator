package nerdctl

// Node side of per-service workload secrets: run secret-fetcher in its own
// short-lived container, then give the app the resulting directory read-only.
// See docs/workload-secrets-design.md.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

// secretsLabel lists a container's fetched secret files, so a start can check
// they are still there.
const secretsLabel = "orchestrator.secrets"

// SetFetcherImage sets the image that runs secret-fetcher on this node.
func (c *Client) SetFetcherImage(image string) { c.fetcherImage = image }

// fetchedRoot holds one directory per container on tmpfs: "out" is mounted
// into the app, "creds" exists only while the fetcher runs.
func fetchedRoot(container string) string {
	return filepath.Join(filepath.Dir(secretsRuntimeRoot()), "fetched", container)
}

// PrepareSecrets does what must happen before a one-time credential is minted:
// pull both images and check the app's user is known.
func (c *Client) PrepareSecrets(ctx context.Context, spec types.ContainerSpec, registryCABundle string) error {
	if c.fetcherImage == "" {
		return errors.New("this node has no secret-fetcher image: the orchestrator was built without it, or its local registry is disabled")
	}
	if err := c.Pull(ctx, c.fetcherImage, true); err != nil {
		return fmt.Errorf("pull secret-fetcher image: %w", err)
	}
	if err := c.ensureImage(ctx, spec.Image, spec.InsecureRegistry, registryCABundle); err != nil {
		return err
	}
	_, _, err := c.secretOwner(ctx, spec)
	return err
}

func (c *Client) ensureImage(ctx context.Context, image string, insecure bool, registryCABundle string) error {
	if _, err := c.run(ctx, "image", "inspect", "--", image); err == nil {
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

// secretOwner returns who should own the secret files: the definition's value
// if given, otherwise the image's user.
func (c *Client) secretOwner(ctx context.Context, spec types.ContainerSpec) (uid, gid int, err error) {
	if owner := spec.SecretOwners[""]; owner != "" {
		return types.ParseSecretOwner(owner)
	}
	out, err := c.run(ctx, "image", "inspect", "--", spec.Image)
	if err != nil {
		return 0, 0, fmt.Errorf("inspect %s: %w", spec.Image, err)
	}
	var images []struct {
		Config struct {
			User string
		}
	}
	if err := json.Unmarshal(out, &images); err != nil || len(images) == 0 {
		return 0, 0, fmt.Errorf("inspect %s: unreadable output", spec.Image)
	}
	switch user := images[0].Config.User; user {
	case "", "root":
		return 0, 0, nil
	default:
		uid, gid, err = types.ParseSecretOwner(user)
		if err != nil {
			return 0, 0, fmt.Errorf("image %s runs as %q; give the secret file owner as a numeric uid[:gid]", spec.Image, user)
		}
		return uid, gid, nil
	}
}

// fetchSecrets runs the fetcher for one container and returns the directory to
// mount at /run/secrets.
func (c *Client) fetchSecrets(ctx context.Context, workloadID string, spec types.ContainerSpec, fetch *types.SecretFetch) (outDir string, err error) {
	if fetch == nil || len(fetch.Logins) != 1 {
		return "", errors.New("container declares secrets but the placement carried no login for them")
	}
	if c.fetcherImage == "" {
		return "", errors.New("this node has no secret-fetcher image")
	}
	login := fetch.Logins[0]
	uid, gid, err := c.secretOwner(ctx, spec)
	if err != nil {
		return "", err
	}

	root := fetchedRoot(spec.Name)
	if err := os.RemoveAll(root); err != nil {
		return "", fmt.Errorf("clear %s: %w", root, err)
	}
	if err := verifyTmpfs(root); err != nil {
		return "", err
	}
	outDir, credsDir := filepath.Join(root, "out"), filepath.Join(root, "creds")
	defer func() {
		_ = os.RemoveAll(credsDir)
		if err != nil {
			_ = os.RemoveAll(root)
		}
	}()
	for _, dir := range []string{outDir, credsDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", err
		}
	}
	for name, value := range map[string]string{"role_id": login.RoleID, "wrap_token": login.WrapToken, "ca.pem": fetch.CABundle} {
		if err := os.WriteFile(filepath.Join(credsDir, name), []byte(value), 0o400); err != nil {
			return "", err
		}
	}

	name := "orch-fetch-" + workloadID
	_, _ = c.run(ctx, "rm", "-f", "--", name) // left over from an interrupted start
	if _, err := c.run(ctx, fetcherArgs(name, c.fetcherImage, credsDir, outDir, fetch, uid, gid)...); err != nil {
		return "", fmt.Errorf("fetch secrets for %s: %w", login.Identity, err)
	}
	return outDir, nil
}

// fetcherArgs builds the fetcher's `nerdctl run`. Credentials travel only in
// files: arguments and environment are visible to `nerdctl inspect`.
func fetcherArgs(name, image, credsDir, outDir string, fetch *types.SecretFetch, uid, gid int) []string {
	login := fetch.Logins[0]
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
		"-uid", strconv.Itoa(uid),
		"-gid", strconv.Itoa(gid),
	}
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
	names := existing.Config.Labels[secretsLabel]
	if names == "" {
		return nil
	}
	for _, name := range strings.Split(names, ",") {
		if _, err := os.Stat(filepath.Join(fetchedRoot(container), "out", name)); err != nil {
			return fmt.Errorf("cannot start %s: its secret files are gone (after a reboot, for example); redeploy it to fetch them again", container)
		}
	}
	return nil
}
