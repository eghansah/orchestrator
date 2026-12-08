package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

const stackYAML = `services:
  api:
    image: api-image
    user: 1000
    volumes: ["data:/data"]
  db:
    image: db-image
    labels:
      team: shop
  web:
    image: web-image
`

// stackFake stands in for nerdctl. The fetcher writes the files it is asked
// for (failing for failService), and services named in running report a
// running container fetched for spec "h1".
func stackFake(t *testing.T, failService string, running ...string) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "` + log + `"
case "$*" in
  *"image inspect"*) echo '[{"Config":{"User":""}}]' ;;
  *" ps -q "*) for s in ` + strings.Join(running, " ") + `; do echo "id-$s"; done ;;
  *" inspect "*)
    for last; do :; done
    echo '[{"Config":{"Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"'"${last#id-}"'","orchestrator.secrets-spec":"h1"}},"State":{}}]' ;;
  *" run --rm "*)
    case "$*" in *"-service shop.` + failService + ` "*) echo "login refused" >&2; exit 1 ;; esac
    out=; require=
    while [ $# -gt 0 ]; do
      case "$1" in
        *:/run/secrets) out=${1%:/run/secrets} ;;
        -require) require=$2 ;;
      esac
      shift
    done
    for n in $(echo "$require" | tr , ' '); do echo new > "$out/$n"; done ;;
esac
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Client{binary: bin, namespace: "test", fetcherImage: "fetcher:v1"}, log
}

var (
	stackSpec = types.ComposeStackSpec{Name: "shop", ComposeYAML: stackYAML,
		Secrets: []types.ServiceSecret{{Service: "api", Name: "KEY"}, {Service: "db", Name: "PASS"}}}
	stackFetch = &types.SecretFetch{Address: "https://bao:8200", CABundle: "CA", KVMount: "secret",
		Logins: []types.SecretLogin{
			{Service: "api", Identity: "shop.api", RoleID: "R1", WrapToken: "W1", Require: []string{"KEY"}},
			{Service: "db", Identity: "shop.db", RoleID: "R2", WrapToken: "W2", Require: []string{"PASS"}},
		}}
)

func mountedSecret(t *testing.T, service, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fetchedStackRoot("shop"), service, "out", name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func writeOldSecret(t *testing.T, service, name string) {
	t.Helper()
	dir := filepath.Join(fetchedStackRoot("shop"), service, "out")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMountStackSecretsPerService(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := stackFake(t, "none")
	out, err := c.mountStackSecrets(context.Background(), "wl1", "h1", stackSpec, stackYAML, "", stackFetch)
	if err != nil {
		t.Fatal(err)
	}
	services, err := types.ComposeServices(out)
	if err != nil {
		t.Fatal(err)
	}
	for service, want := range map[string]bool{"api": true, "db": true, "web": false} {
		got := strings.Contains(strings.Join(services[service].Binds, " "), "/run/secrets")
		if got != want {
			t.Errorf("%s has secret mount = %v", service, got)
		}
	}
	if err := checkComposeSecretFiles(out); err != nil {
		t.Error(err)
	}
	ran := calls(t, log)
	// api runs as its compose user, db as its image's.
	for _, want := range []string{"-service shop.api -require KEY -uid 1000", "-service shop.db -require PASS -uid 0"} {
		if !strings.Contains(ran, want) {
			t.Errorf("missing %q in:\n%s", want, ran)
		}
	}
	if err := os.RemoveAll(fetchedStackRoot("shop")); err != nil {
		t.Fatal(err)
	}
	if err := checkComposeSecretFiles(out); err == nil {
		t.Error("recovery would start services without their secrets")
	}
}

func TestMountStackSecretsLeavesRunningServicesAlone(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := stackFake(t, "none", "api")
	writeOldSecret(t, "api", "KEY")
	writeOldSecret(t, "db", "PASS")
	if _, err := c.mountStackSecrets(context.Background(), "wl1", "h1", stackSpec, stackYAML, "", stackFetch); err != nil {
		t.Fatal(err)
	}
	if api, db := mountedSecret(t, "api", "KEY"), mountedSecret(t, "db", "PASS"); api != "old" || db != "new" {
		t.Errorf("api = %q, db = %q", api, db)
	}
	if strings.Contains(calls(t, log), "-service shop.api") {
		t.Error("fetched for a running service")
	}

	// A changed stack replaces the running service's files too.
	if _, err := c.mountStackSecrets(context.Background(), "wl1", "h2", stackSpec, stackYAML, "", stackFetch); err != nil {
		t.Fatal(err)
	}
	if got := mountedSecret(t, "api", "KEY"); got != "new" {
		t.Errorf("api after redeploy = %q", got)
	}
}

func TestFailedStackFetchChangesNothing(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := stackFake(t, "db")
	writeOldSecret(t, "api", "KEY")
	c.dataDir = t.TempDir()
	err := c.ComposeUpWithSecrets(context.Background(), "wl1", "h1", stackSpec, nil, "", nil, stackFetch)
	if err == nil || !strings.Contains(err.Error(), "shop.db") {
		t.Fatalf("err = %v", err)
	}
	if got := mountedSecret(t, "api", "KEY"); got != "old" {
		t.Errorf("api = %q", got)
	}
	if _, err := os.Stat(filepath.Join(fetchedStackRoot("shop"), "api", "new")); !os.IsNotExist(err) {
		t.Error("unused fetch left behind")
	}
	if strings.Contains(calls(t, log), " compose ") {
		t.Error("stack started anyway")
	}
}

func TestStackWithoutLoginIsRefused(t *testing.T) {
	c, log := stackFake(t, "none")
	c.dataDir = t.TempDir()
	if err := c.ComposeUp(context.Background(), "wl1", stackSpec, nil, "", nil); err == nil {
		t.Fatal("started a stack with declared secrets and no logins")
	}
	if data, _ := os.ReadFile(log); strings.Contains(string(data), " compose ") {
		t.Error("stack started anyway")
	}
}
