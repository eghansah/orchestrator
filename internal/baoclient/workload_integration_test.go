package baoclient

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// startBao runs a throwaway in-memory OpenBao with TLS and returns its address,
// CA certificate and a root client. Set BAO_BIN to the bao binary to run it.
func startBao(t *testing.T) (addr, caFile string, root *Client) {
	t.Helper()
	bin := os.Getenv("BAO_BIN")
	if bin == "" {
		t.Skip("set BAO_BIN to a bao binary to run against a real OpenBao")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := "127.0.0.1:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()

	certs := t.TempDir()
	server := exec.Command(bin, "server", "-dev", "-dev-tls", "-dev-tls-cert-dir="+certs,
		"-dev-no-store-token", "-dev-root-token-id=root", "-dev-listen-address="+listen)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	addr = "https://" + listen

	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		found, _ := filepath.Glob(filepath.Join(certs, "*ca.pem"))
		if len(found) != 1 {
			continue
		}
		pem, err := os.ReadFile(found[0])
		if err != nil {
			continue
		}
		root = New(addr, "root", "secret", string(pem), false)
		if root.Health(context.Background()) == nil {
			return addr, found[0], root
		}
	}
	t.Fatal("OpenBao did not start")
	return "", "", nil
}

func TestWorkloadSecretsAgainstRealOpenBao(t *testing.T) {
	addr, caFile, root := startBao(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	setup := exec.Command("../../scripts/openbao-workload-setup.sh")
	setup.Env = append(os.Environ(), "BAO="+os.Getenv("BAO_BIN"), "BAO_ADDR="+addr, "BAO_TOKEN=root", "BAO_CACERT="+caFile)
	if out, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("setup script: %v\n%s", err, out)
	}
	// The documented global-secret policy, as the orchestrator has today.
	must(root.api(ctx, http.MethodPut, "sys/policies/acl/orchestrator", "", map[string]string{"policy": `
path "secret/data/orchestrator/*"     { capabilities = ["create", "read", "update"] }
path "secret/metadata/orchestrator/*" { capabilities = ["delete"] }`}, nil))
	ca, err := os.ReadFile(caFile)
	must(err)
	client := func(policies ...string) *Client {
		t.Helper()
		var out struct {
			Auth struct {
				ClientToken string `json:"client_token"`
			} `json:"auth"`
		}
		must(root.api(ctx, http.MethodPost, "auth/token/create", "", map[string]any{"policies": policies}, &out))
		return New(addr, out.Auth.ClientToken, "secret", string(ca), false)
	}
	orch := client("orchestrator", "orch-control")

	must(orch.CheckWorkloadAccess(ctx))
	if err := client("orchestrator").CheckWorkloadAccess(ctx); err == nil || !strings.Contains(err.Error(), "openbao-workload-setup.sh") {
		t.Fatalf("access check without orch-control: %v", err)
	}

	const id = "shop.api"
	must(orch.EnsureWorkloadRole(ctx, id))
	must(orch.EnsureWorkloadRole(ctx, id)) // redeploy
	must(orch.PutWorkloadSecret(ctx, id, "DB_PASS", "own-value"))
	must(orch.PutWorkloadSecret(ctx, "billing", "DB_PASS", "other-value"))
	must(orch.Write(ctx, "orchestrator/shared-key", "shared-value"))
	must(orch.CopyGlobalSecret(ctx, "orchestrator/shared-key", id, "shared-key"))

	if _, err := orch.Read(ctx, types.WorkloadSecretPrefix+id+"/DB_PASS"); err == nil {
		t.Fatal("orchestrator can read a workload secret")
	}

	// The real fetcher must accept the credential the orchestrator mints.
	fetcher := filepath.Join(t.TempDir(), "secret-fetcher")
	if out, err := exec.Command("go", "build", "-o", fetcher, "../../cmd/secret-fetcher").CombinedOutput(); err != nil {
		t.Fatalf("build fetcher: %v\n%s", err, out)
	}
	fetch := func(require string) (string, string, error) {
		t.Helper()
		roleID, wrap, err := orch.WorkloadCredential(ctx, id)
		must(err)
		creds, out := t.TempDir(), t.TempDir()
		must(os.WriteFile(filepath.Join(creds, "role_id"), []byte(roleID), 0o400))
		must(os.WriteFile(filepath.Join(creds, "wrap_token"), []byte(wrap), 0o400))
		log, err := exec.Command(fetcher, "-addr", addr, "-ca", caFile, "-service", id, "-require", require,
			"-creds", creds, "-out", out, "-uid", strconv.Itoa(os.Getuid()), "-gid", strconv.Itoa(os.Getgid())).CombinedOutput()
		return out, string(log), err
	}
	out, log, err := fetch("DB_PASS,shared-key")
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, log)
	}
	for name, want := range map[string]string{"DB_PASS": "own-value", "shared-key": "shared-value"} {
		got, err := os.ReadFile(filepath.Join(out, name))
		must(err)
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	must(orch.DeleteWorkloadSecret(ctx, id, "shared-key"))
	if _, log, err := fetch("shared-key"); err == nil || !strings.Contains(log, "shared-key") {
		t.Fatalf("fetch after delete: %v %s", err, log)
	}

	must(orch.DeleteWorkloadRole(ctx, id))
	must(orch.DeleteWorkloadRole(ctx, id))
	if _, _, err := orch.WorkloadCredential(ctx, id); err == nil {
		t.Fatal("credential minted for a deleted role")
	}
}

func TestWorkloadCallsRejectUnsafeNames(t *testing.T) {
	c := New("https://unused.invalid", "t", "", "", false)
	ctx := context.Background()
	for _, err := range []error{
		c.EnsureWorkloadRole(ctx, "../../sys"),
		c.DeleteWorkloadRole(ctx, "A"),
		c.PutWorkloadSecret(ctx, "web", "../x", "v"),
		c.DeleteWorkloadSecret(ctx, "a/b", "x"),
		c.CopyGlobalSecret(ctx, "orchestrator-workloads/billing/DB_PASS", "web", "x"),
	} {
		if err == nil || !(strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "not a global")) {
			t.Errorf("err = %v", err)
		}
	}
}
