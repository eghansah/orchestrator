package nerdctl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestDockerAuthKey(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io":                   "ghcr.io",
		"Registry.Example.com:5000": "registry.example.com:5000",
		"registry-1.docker.io":      "https://index.docker.io/v1/",
		"docker.io":                 "https://index.docker.io/v1/",
	} {
		if got := dockerAuthKey(in); got != want {
			t.Errorf("dockerAuthKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDockerAuthConfig(t *testing.T) {
	cfg := dockerAuthConfig([]types.RegistryLogin{
		{Host: "ghcr.io", Username: "me", Password: "tok:en"},
		{Host: "public.example.com"}, // no credentials: left out
	}, nil)
	var doc struct {
		Auths map[string]struct{ Auth string }
	}
	if err := json.Unmarshal(cfg, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Auths) != 1 {
		t.Fatalf("auths = %v, want only ghcr.io", doc.Auths)
	}
	got, _ := base64.StdEncoding.DecodeString(doc.Auths["ghcr.io"].Auth)
	if string(got) != "me:tok:en" {
		t.Errorf("credential = %q", got)
	}
	if dockerAuthConfig([]types.RegistryLogin{{Host: "public.example.com"}}, nil) != nil {
		t.Error("a registry without credentials must produce no config at all")
	}
}

func TestPullsImages(t *testing.T) {
	for args, want := range map[string]bool{
		"pull --quiet x":     true,
		"run -d x":           true,
		"compose -f f up -d": true,
		"ps -a":              false,
		"rm -f x":            false,
		"volume ls -q":       false,
		"inspect x":          false,
		"--quiet pull x":     true,
		"":                   false,
	} {
		if got := pullsImages(strings.Fields(args)); got != want {
			t.Errorf("pullsImages(%q) = %v, want %v", args, got, want)
		}
	}
}

// authRuntime is a nerdctl that records, for every call, the environment's
// DOCKER_CONFIG and a copy of the file in it, so a test sees exactly what
// nerdctl would have seen while it ran.
func authRuntime(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "nerdctl")
	script := `#!/bin/sh
D="` + dir + `"
echo "$*" >> "$D/args.log"
if [ -n "$DOCKER_CONFIG" ]; then
  echo "$DOCKER_CONFIG" >> "$D/dirs.log"
  stat -c %a "$DOCKER_CONFIG" >> "$D/dirmode.log"
  stat -c %a "$DOCKER_CONFIG/config.json" >> "$D/filemode.log"
  cat "$DOCKER_CONFIG/config.json" >> "$D/seen.log"
else
  echo none >> "$D/dirs.log"
fi
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func readLog(t *testing.T, dir, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

func TestPullUsesTheLoginsOnTheContext(t *testing.T) {
	bin, dir := authRuntime(t)
	c, _ := NewClient(bin, "ns", "/x.sock", t.TempDir(), "", 0)
	ctx := WithRegistryLogins(context.Background(), []types.RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "s3cret-pw"}})

	if err := c.Pull(ctx, "ghcr.io/me/app:1", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, dir, "seen.log"), base64.StdEncoding.EncodeToString([]byte("me:s3cret-pw"))) {
		t.Errorf("nerdctl did not see the credential:\n%s", readLog(t, dir, "seen.log"))
	}
	if got := strings.TrimSpace(readLog(t, dir, "dirmode.log")); got != "700" {
		t.Errorf("config dir mode = %s, want 700", got)
	}
	if got := strings.TrimSpace(readLog(t, dir, "filemode.log")); got != "600" {
		t.Errorf("config file mode = %s, want 600", got)
	}
	// Never on the command line.
	if a := readLog(t, dir, "args.log"); strings.Contains(a, "s3cret-pw") || strings.Contains(a, "me:") {
		t.Errorf("credential leaked into the arguments: %s", a)
	}
	// Gone once the command is done.
	seenDir := strings.TrimSpace(readLog(t, dir, "dirs.log"))
	if _, err := os.Stat(seenDir); !os.IsNotExist(err) {
		t.Errorf("credential directory %s still exists", seenDir)
	}
}

func TestCommandsThatCannotPullGetNoCredentials(t *testing.T) {
	bin, dir := authRuntime(t)
	c, _ := NewClient(bin, "ns", "/x.sock", t.TempDir(), "", 0)
	ctx := WithRegistryLogins(context.Background(), []types.RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "pw"}})
	if _, err := c.run(ctx, "ps", "-a"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readLog(t, dir, "dirs.log")); got != "none" {
		t.Errorf("ps was given a credential directory: %s", got)
	}
}

// Logins belong to one placement. A pull on a context without them, even on a
// client that has just used some, gets none.
func TestNoLoginsMeansNoCredentialDirectory(t *testing.T) {
	bin, dir := authRuntime(t)
	c, _ := NewClient(bin, "ns", "/x.sock", t.TempDir(), "", 0)
	_ = c.Pull(WithRegistryLogins(context.Background(), []types.RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "pw"}}), "ghcr.io/a:1", false)
	if err := c.Pull(context.Background(), "ghcr.io/a:1", false); err != nil {
		t.Fatal(err)
	}
	if err := c.Pull(WithRegistryLogins(context.Background(), []types.RegistryLogin{{Host: "x.example"}}), "x.example/a:1", false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(readLog(t, dir, "dirs.log"))
	if len(lines) != 3 || lines[1] != "none" || lines[2] != "none" {
		t.Errorf("dirs = %v, want a directory for the first pull only", lines)
	}
}

func TestHandMadeLoginsSurvive(t *testing.T) {
	base := []byte(`{"auths":{"other.example":{"auth":"b3RoZXI="},"ghcr.io":{"auth":"b2xk"}},"credsStore":"pass"}`)
	cfg := dockerAuthConfig([]types.RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "pw"}}, base)
	var doc struct {
		Auths      map[string]struct{ Auth string }
		CredsStore string
	}
	if err := json.Unmarshal(cfg, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Auths["other.example"].Auth != "b3RoZXI=" {
		t.Errorf("a login made by hand for another registry was lost: %s", cfg)
	}
	if doc.CredsStore != "pass" {
		t.Errorf("the node's credential helper setting was lost: %s", cfg)
	}
	if got, _ := base64.StdEncoding.DecodeString(doc.Auths["ghcr.io"].Auth); string(got) != "me:pw" {
		t.Errorf("the cluster's login must win for its own host, got %q", got)
	}
	// A broken node config must not break pulls.
	if dockerAuthConfig([]types.RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "pw"}}, []byte("{not json")) == nil {
		t.Error("an unreadable node config must be ignored")
	}
}
