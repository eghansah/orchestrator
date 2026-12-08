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
	return c.imageOwner(ctx, spec.Image)
}

func (c *Client) imageOwner(ctx context.Context, image string) (uid, gid int, err error) {
	out, err := c.run(ctx, "image", "inspect", "--", image)
	if err != nil {
		return 0, 0, fmt.Errorf("inspect %s: %w", image, err)
	}
	var images []struct {
		Config struct {
			User string
		}
	}
	if err := json.Unmarshal(out, &images); err != nil || len(images) == 0 {
		return 0, 0, fmt.Errorf("inspect %s: unreadable output", image)
	}
	return userOwner("image "+image, images[0].Config.User)
}

// userOwner turns a configured user into numeric ids. Names are refused: they
// only resolve inside the image.
func userOwner(source, user string) (uid, gid int, err error) {
	if user == "" || user == "root" {
		return 0, 0, nil
	}
	uid, gid, err = types.ParseSecretOwner(user)
	if err != nil {
		return 0, 0, fmt.Errorf("%s runs as %q; give the secret file owner as a numeric uid[:gid]", source, user)
	}
	return uid, gid, nil
}

// fetchSecrets runs the fetcher for one container and returns the directory to
// mount at /run/secrets.
func (c *Client) fetchSecrets(ctx context.Context, workloadID string, spec types.ContainerSpec, fetch *types.SecretFetch) (string, error) {
	if fetch == nil || len(fetch.Logins) != 1 {
		return "", errors.New("container declares secrets but the placement carried no login for them")
	}
	uid, gid, err := c.secretOwner(ctx, spec)
	if err != nil {
		return "", err
	}
	return c.runFetcher(ctx, "orch-fetch-"+workloadID, fetchedRoot(spec.Name), fetch, fetch.Logins[0], uid, gid)
}

// runFetcher fills root/out with one service's secrets, replacing root.
func (c *Client) runFetcher(ctx context.Context, name, root string, fetch *types.SecretFetch, login types.SecretLogin, uid, gid int) (outDir string, err error) {
	if c.fetcherImage == "" {
		return "", errors.New("this node has no secret-fetcher image")
	}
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
	for file, value := range map[string]string{"role_id": login.RoleID, "wrap_token": login.WrapToken, "ca.pem": fetch.CABundle} {
		if err := os.WriteFile(filepath.Join(credsDir, file), []byte(value), 0o400); err != nil {
			return "", err
		}
	}

	_, _ = c.run(ctx, "rm", "-f", "--", name) // left over from an interrupted start
	if _, err := c.run(ctx, fetcherArgs(name, c.fetcherImage, credsDir, outDir, fetch, login, uid, gid)...); err != nil {
		return "", fmt.Errorf("fetch secrets for %s: %w", login.Identity, err)
	}
	return outDir, nil
}

// fetcherArgs builds the fetcher's `nerdctl run`. Credentials travel only in
// files: arguments and environment are visible to `nerdctl inspect`.
func fetcherArgs(name, image, credsDir, outDir string, fetch *types.SecretFetch, login types.SecretLogin, uid, gid int) []string {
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
