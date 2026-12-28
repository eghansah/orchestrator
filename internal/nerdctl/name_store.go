package nerdctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

// IsContainerNotFound deliberately excludes socket, permission, and runtime
// errors. Failure to inspect a container is not proof that it is absent.
func IsContainerNotFound(err error) bool {
	if err == nil {
		return false
	}
	return notFound.MatchString(err.Error())
}

// notFound matches nerdctl's not-found wording across versions, e.g.
// "no such container: web", "no such object: web" and the multi-error form
// "1 errors: [no such object meshrouterd]". The word boundary keeps
// look-alikes such as "no such containerd socket" out.
var notFound = regexp.MustCompile(`(?i)no such (container|object)\b`)

var nameConflict = regexp.MustCompile(`name "([^"]+)" is already used by ID "([a-f0-9]{64})"`)
var containerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

// RecoverNameConflict repairs only the exact name/ID reported by nerdctl.
func (c *Client) RecoverNameConflict(ctx context.Context, name, output string) (bool, error) {
	text := strings.ReplaceAll(output, `\"`, `"`)
	match := nameConflict.FindStringSubmatch(text)
	if len(match) != 3 || match[1] != name {
		return false, nil
	}
	return c.recoverStaleName(ctx, name, match[2])
}

func (c *Client) RecoverStaleName(ctx context.Context, name string) (bool, error) {
	return c.recoverStaleName(ctx, name, "")
}

func (c *Client) recoverStaleName(ctx context.Context, name, expectedID string) (bool, error) {
	if name != "ingressd" && name != "meshrouterd" {
		return false, fmt.Errorf("refusing name-store repair for unmanaged service %q", name)
	}
	if err := validateName(c.namespace); err != nil {
		return false, err
	}
	root, err := nerdctlDataRoot()
	if err != nil {
		return false, err
	}
	address := strings.TrimPrefix(c.address, "unix://")
	if address == "" {
		address = detectContainerdSocket()
	}
	address = stableAddress(address)
	// rootlessSocket exists only inside RootlessKit's namespaces.
	if address != rootlessSocket {
		address, err = filepath.EvalSymlinks(address)
		if err != nil {
			return false, fmt.Errorf("resolve containerd socket for name-store repair: %w", err)
		}
	}
	hash := addressHash(address)
	// nerdctl scopes its store by the canonical socket hash. Never scan or
	// modify stores belonging to other sockets, namespaces, or container IDs.
	store := filepath.Join(root, hash)
	dir := filepath.Join(store, "names", c.namespace)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer unix.Flock(fd, unix.LOCK_UN)
	recordFD, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	record := os.NewFile(uintptr(recordFD), name)
	defer record.Close()
	info, err := record.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("invalid name-store record for %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(record, 66))
	if err != nil {
		return false, err
	}
	id := strings.TrimSpace(string(data))
	if !containerID.MatchString(id) {
		return false, fmt.Errorf("invalid name-store ID for %s", name)
	}
	if expectedID != "" && id != expectedID {
		return false, nil
	}
	for _, target := range []string{id, name} {
		_, err := c.runStdout(ctx, "inspect", "--type=container", target)
		if err == nil {
			return false, fmt.Errorf("name %s is owned by an existing container; refusing orphan repair", name)
		}
		if !IsContainerNotFound(err) {
			return false, fmt.Errorf("cannot verify orphaned name %s: %w", name, err)
		}
	}
	backupDir := filepath.Join(store, "orphaned-names", c.namespace)
	if err := os.MkdirAll(backupDir, 0700); err != nil {
		return false, err
	}
	backup := filepath.Join(backupDir, fmt.Sprintf("%s-%s-%d", name, id, time.Now().UnixNano()))
	if err := unix.Renameat(fd, name, unix.AT_FDCWD, backup); err != nil {
		return false, err
	}
	slog.Warn("backed up orphaned nerdctl name reservation", "service", name, "container_id", id, "backup", backup)
	return true, nil
}

func nerdctlDataRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		configHome = filepath.Join(home, ".config")
	}
	root := filepath.Join(dataHome, "nerdctl")
	configPath := filepath.Join(configHome, "nerdctl", "nerdctl.toml")
	if os.Geteuid() == 0 {
		root = "/var/lib/nerdctl"
		configPath = "/etc/nerdctl/nerdctl.toml"
	}
	if path, explicit := os.LookupEnv("NERDCTL_TOML"); explicit {
		configPath = path
	}
	if configPath == "" {
		return root, nil
	}
	data, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		return root, nil
	}
	if err != nil {
		return "", err
	}
	var cfg struct {
		DataRoot string `toml:"data_root"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return "", fmt.Errorf("read nerdctl data root: %w", err)
	}
	if cfg.DataRoot != "" {
		root = cfg.DataRoot
	}
	return root, nil
}
