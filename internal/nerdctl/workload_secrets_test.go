package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/eghansah/orchestrator/pkg/types"
)

// secretsFake stands in for nerdctl, reporting an image user and container
// labels, and logging every call.
func secretsFake(t *testing.T, imageUser, secretsOnContainer string) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "` + log + `"
case "$*" in
  *"image inspect"*) echo '[{"Config":{"User":"` + imageUser + `"}}]' ;;
  *" inspect "*)     echo '[{"Config":{"Labels":{"orchestrator.secrets":"` + secretsOnContainer + `","orchestrator.secrets-dir":"'"$XDG_RUNTIME_DIR"'/orchestrator/fetched/web/out"}},"State":{}}]' ;;
esac
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Client{binary: bin, namespace: "test", fetcherImage: "fetcher:v1"}, log
}

// tmpfsRuntimeDir points XDG_RUNTIME_DIR at a scratch directory on tmpfs.
func tmpfsRuntimeDir(t *testing.T) {
	t.Helper()
	var st unix.Statfs_t
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" || unix.Statfs(base, &st) != nil || int64(st.Type) != int64(unix.TMPFS_MAGIC) {
		t.Skip("needs XDG_RUNTIME_DIR on tmpfs")
	}
	dir, err := os.MkdirTemp(base, "orch-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
}

var testFetch = &types.SecretFetch{Address: "https://bao:8200", CABundle: "CA", KVMount: "secret",
	Logins: []types.SecretLogin{{Identity: "web", RoleID: "ROLE-ID", WrapToken: "WRAP-TOKEN", Require: []string{"A", "B"}}}}

func TestSecretOwner(t *testing.T) {
	for _, tc := range []struct {
		imageUser, declared string
		uid, gid            int
		wantErr             bool
	}{
		{imageUser: ""},
		{imageUser: "root"},
		{imageUser: "101:102", uid: 101, gid: 102},
		{imageUser: "nginx", wantErr: true},
		{imageUser: "nginx", declared: "101", uid: 101, gid: 101},
	} {
		c, _ := secretsFake(t, tc.imageUser, "")
		spec := types.ContainerSpec{Image: "img"}
		if tc.declared != "" {
			spec.SecretOwners = map[string]string{"": tc.declared}
		}
		uid, gid, err := c.secretOwner(context.Background(), spec)
		if (err != nil) != tc.wantErr || uid != tc.uid || gid != tc.gid {
			t.Errorf("%+v: got %d:%d %v", tc, uid, gid, err)
		}
	}
}

func TestFetchSecretsKeepsCredentialsOutOfArguments(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := secretsFake(t, "1000", "")
	out, err := c.fetchSecrets(context.Background(), "wl1", types.ContainerSpec{Name: "web", Image: "img"}, testFetch)
	if err != nil {
		t.Fatal(err)
	}
	ran := calls(t, log)
	for _, secret := range []string{"ROLE-ID", "WRAP-TOKEN"} {
		if strings.Contains(ran, secret) {
			t.Errorf("%s appears in a command line", secret)
		}
	}
	for _, want := range []string{"--cap-drop ALL --cap-add CHOWN", "--read-only", "-service web -require A,B -uid 1000 -gid 1000"} {
		if !strings.Contains(ran, want) {
			t.Errorf("fetcher run lacks %q:\n%s", want, ran)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(out), "creds")); !os.IsNotExist(err) {
		t.Errorf("credential directory left behind: %v", err)
	}
}

func TestRunContainerRefusesDeclaredSecretsWithoutLogin(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := secretsFake(t, "", "")
	spec := types.ContainerSpec{Name: "web", Image: "img", Secrets: []types.ServiceSecret{{Name: "A"}}}
	err := c.RunContainer(context.Background(), "wl1", "", spec, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "no login") {
		t.Fatalf("err = %v", err)
	}
	for _, line := range strings.Split(calls(t, log), "\n") {
		if strings.Contains(line, " run ") {
			t.Fatalf("started anyway: %s", line)
		}
	}
}

func TestStartRefusedWhenSecretFilesAreGone(t *testing.T) {
	tmpfsRuntimeDir(t)
	c, log := secretsFake(t, "", "A")
	for _, start := range []func(context.Context, string) error{c.StartContainer, c.RestartContainer} {
		if err := start(context.Background(), "web"); err == nil || !strings.Contains(err.Error(), "secret files are gone") {
			t.Fatalf("err = %v", err)
		}
	}
	if ran := calls(t, log); strings.Contains(ran, " start ") || strings.Contains(ran, " restart ") {
		t.Fatalf("started anyway:\n%s", ran)
	}

	out := filepath.Join(fetchedRoot("web"), "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "A"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := c.StartContainer(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
}
