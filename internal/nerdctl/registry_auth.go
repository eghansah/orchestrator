package nerdctl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

type loginsKey struct{}

// WithRegistryLogins returns a context whose nerdctl pulls use logins. The
// leader sends a node only the logins for the images it is about to pull, with
// the placement, so a node holds no registry password the rest of the time.
func WithRegistryLogins(ctx context.Context, logins []types.RegistryLogin) context.Context {
	if len(logins) == 0 {
		return ctx
	}
	return context.WithValue(ctx, loginsKey{}, logins)
}

func loginsFrom(ctx context.Context) []types.RegistryLogin {
	l, _ := ctx.Value(loginsKey{}).([]types.RegistryLogin)
	return l
}

// dockerAuthKey is the key a docker config file uses for a registry host. Docker
// Hub is the one exception: its key is a fixed URL, not the host.
func dockerAuthKey(host string) string {
	if types.RegistryKey(host) == "docker.io" {
		return "https://index.docker.io/v1/"
	}
	return types.RegistryKey(host)
}

// dockerAuthConfig renders logins as a docker
// config.json, on top of base (the node's own config, or nil), so a login made
// by hand on the node for another registry keeps working. Docker clients send
// an entry only to its own host, so one registry's credential never reaches
// another. It returns nil when no registry has credentials.
func dockerAuthConfig(logins []types.RegistryLogin, base []byte) []byte {
	type entry struct {
		Auth string `json:"auth"`
	}
	added := map[string]entry{}
	for _, l := range logins {
		if l.Username == "" || l.Host == "" {
			continue
		}
		added[dockerAuthKey(l.Host)] = entry{Auth: base64.StdEncoding.EncodeToString([]byte(l.Username + ":" + l.Password))}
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

// withRegistryAuth points cmd at a private docker config holding the logins on
// ctx, when args may pull an image. The logins go in a 0600 file in a 0700
// directory that exists only for this one command, never on the command line,
// and never in a log. The returned function removes it.
func withRegistryAuth(ctx context.Context, cmd *exec.Cmd, args []string) func() {
	logins := loginsFrom(ctx)
	if len(logins) == 0 || !pullsImages(args) {
		return func() {}
	}
	cfg := dockerAuthConfig(logins, nodeDockerConfig())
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
