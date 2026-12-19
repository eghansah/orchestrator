package nerdctl

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

// RegistryAuth returns the cluster's registries, with credentials. Every node
// holds them already, because they are part of the replicated cluster state.
type RegistryAuth func() []types.Registry

// SetRegistryAuth makes pulls use the cluster's registry credentials, so an
// operator does not have to run `nerdctl login` on every node. With nil, pulls
// use only what nerdctl finds on its own.
func (c *Client) SetRegistryAuth(auth RegistryAuth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.registryAuth = auth
}

// dockerAuthKey is the key a docker config file uses for a registry. Docker
// Hub is the one exception: its key is a fixed URL, not the host.
func dockerAuthKey(registryURL string) string {
	u, err := url.Parse(strings.TrimSpace(registryURL))
	host := registryURL
	if err == nil && u.Host != "" {
		host = u.Host
	}
	switch host {
	case "docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return "https://index.docker.io/v1/"
	}
	return host
}

// dockerAuthConfig renders the registries that have a username as a docker
// config.json, on top of base (the node's own config, or nil), so a login made
// by hand on the node for another registry keeps working. Docker clients send
// an entry only to its own host, so one registry's credential never reaches
// another. It returns nil when no registry has credentials.
func dockerAuthConfig(registries []types.Registry, base []byte) []byte {
	type entry struct {
		Auth string `json:"auth"`
	}
	added := map[string]entry{}
	for _, r := range registries {
		if r.Username == "" || r.URL == "" {
			continue
		}
		added[dockerAuthKey(r.URL)] = entry{Auth: base64.StdEncoding.EncodeToString([]byte(r.Username + ":" + r.Password))}
	}
	if len(added) == 0 {
		return nil
	}
	doc := map[string]json.RawMessage{}
	if len(base) > 0 {
		if err := json.Unmarshal(base, &doc); err != nil || doc == nil {
			doc = map[string]json.RawMessage{} // unreadable: ignore it rather than fail the pull
		}
	}
	auths := map[string]json.RawMessage{}
	if raw, ok := doc["auths"]; ok {
		_ = json.Unmarshal(raw, &auths)
	}
	for host, e := range added {
		raw, _ := json.Marshal(e)
		auths[host] = raw // the cluster's login wins for its own host
	}
	doc["auths"], _ = json.Marshal(auths)
	out, _ := json.Marshal(doc)
	return out
}

// nodeDockerConfig reads the docker config nerdctl would use without us.
func nodeDockerConfig() []byte {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(home, ".docker")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	return b
}

// pullsImages reports whether a nerdctl command line may fetch an image. args
// follow the global flags, so the subcommand is the first argument.
func pullsImages(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		switch a {
		case "pull", "run", "create", "compose":
			return true
		}
		return false
	}
	return false
}

// withRegistryAuth points cmd at a private docker config holding the cluster's
// registry credentials, when args may pull an image. The credentials go in a
// 0600 file in a 0700 directory that exists only for this one command, never
// on the command line, and never in a log. The returned function removes it.
func (c *Client) withRegistryAuth(cmd *exec.Cmd, args []string) func() {
	c.mu.Lock()
	auth := c.registryAuth
	c.mu.Unlock()
	if auth == nil || !pullsImages(args) {
		return func() {}
	}
	cfg := dockerAuthConfig(auth(), nodeDockerConfig())
	if cfg == nil {
		return func() {}
	}
	dir, err := os.MkdirTemp("", "orchestrator-auth-")
	if err != nil {
		return func() {}
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600); err != nil {
		cleanup()
		return func() {}
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "DOCKER_CONFIG="+dir)
	return cleanup
}
