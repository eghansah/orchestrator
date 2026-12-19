package control

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// kvBao is an OpenBao that keeps KV values in memory and can be switched off.
type kvBao struct {
	mu   sync.Mutex
	kv   map[string]string
	down bool
}

func (c *cluster) useKVOpenBao() *kvBao {
	c.t.Helper()
	b := &kvBao{kv: map[string]string{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/secret/metadata/"), "/v1/secret/data/")
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			var body struct{ Data struct{ Value string } }
			_ = json.Unmarshal(raw, &body)
			b.kv[path] = body.Data.Value
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case http.MethodDelete:
			delete(b.kv, path)
			w.WriteHeader(http.StatusNoContent)
		default:
			v, ok := b.kv[path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]string{"value": v}}})
		}
	}))
	c.t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for _, err := range []error{
		c.peer.SetOpenBaoConfig(types.OpenBaoConfig{Address: srv.URL, Token: "t"}),
		c.peer.ApplyTrustedCA(types.TrustedCA{ID: "ca", PEM: string(ca), AppliesToOpenBao: true}),
	} {
		if err != nil {
			c.t.Fatal(err)
		}
	}
	return b
}

func (c *cluster) submitImage(id, image string) {
	c.t.Helper()
	wl := types.Workload{ID: id, Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: id, Image: image, Replicas: 1}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		c.t.Fatal(err)
	}
}

// loginsSent returns the logins of every placement the node has seen.
func (n *fakeNode) loginsSent() map[string]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]string{}
	for _, ls := range n.logins {
		for _, l := range ls {
			out[l.Host] = l.Username + ":" + l.Password
		}
	}
	return out
}

func TestPlacementSendsOnlyTheLoginTheImageNeeds(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	for _, r := range []types.Registry{
		{ID: "r1", Name: "ghcr", URL: "https://ghcr.io", Username: "gh", Password: "ghpw"},
		{ID: "r2", Name: "other", URL: "https://registry.other.example", Username: "o", Password: "opw"},
	} {
		if err := c.peer.ApplyRegistry(r); err != nil {
			t.Fatal(err)
		}
	}
	c.submitImage("w", "ghcr.io/me/app:1")
	c.converge()

	got := node.loginsSent()
	if len(got) != 1 || got["ghcr.io"] != "gh:ghpw" {
		t.Fatalf("logins sent = %v, want only ghcr.io", got)
	}
	// Never kept with the workload in the cluster state.
	for id, wl := range c.peer.State().Workloads {
		if len(wl.RegistryLogins) != 0 {
			t.Errorf("workload %s stores logins", id)
		}
	}
}

func TestPublicImageGetsNoLogin(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	_ = c.peer.ApplyRegistry(types.Registry{ID: "r1", Name: "ghcr", URL: "https://ghcr.io", Username: "gh", Password: "ghpw"})
	c.submitImage("w", "nginx")
	c.converge()
	if got := node.loginsSent(); len(got) != 0 {
		t.Errorf("an image from Docker Hub was sent logins: %v", got)
	}
}

func TestPasswordInOpenBaoIsResolvedAtPlacement(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	bao := c.useKVOpenBao()
	bao.kv["orchestrator/registry/r1"] = "from-bao"
	// No password in the state at all, only the path.
	_ = c.peer.ApplyRegistry(types.Registry{ID: "r1", Name: "ghcr", URL: "https://ghcr.io", Username: "gh", PasswordPath: types.RegistryPasswordPrefix + "r1"})
	c.submitImage("w", "ghcr.io/me/app:1")
	c.converge()
	if got := node.loginsSent(); got["ghcr.io"] != "gh:from-bao" {
		t.Errorf("logins sent = %v", got)
	}
}

// A sealed or unreachable OpenBao must not stop a placement: the pull then
// fails with the registry's own message, or succeeds on a login made by hand.
func TestOpenBaoDownStillPlaces(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	bao := c.useKVOpenBao()
	bao.down = true
	_ = c.peer.ApplyRegistry(types.Registry{ID: "r1", Name: "ghcr", URL: "https://ghcr.io", Username: "gh", PasswordPath: types.RegistryPasswordPrefix + "r1"})
	c.submitImage("w", "ghcr.io/me/app:1")
	c.converge()
	if c.totalPlacements() != 1 {
		t.Fatalf("placements = %d, want 1", c.totalPlacements())
	}
	if got := node.loginsSent(); len(got) != 0 {
		t.Errorf("logins sent = %v, want none", got)
	}
}

func TestStoreRegistryPassword(t *testing.T) {
	c := newCluster(t)
	ctx := context.Background()
	// OpenBao not configured: the caller keeps the password in the state.
	if path, err := c.ctrl.StoreRegistryPassword(ctx, "r1", "pw"); err != nil || path != "" {
		t.Fatalf("without OpenBao: %q, %v", path, err)
	}
	bao := c.useKVOpenBao()
	path, err := c.ctrl.StoreRegistryPassword(ctx, "r1", "pw")
	if err != nil || path != types.RegistryPasswordPrefix+"r1" {
		t.Fatalf("with OpenBao: %q, %v", path, err)
	}
	if bao.kv["orchestrator/registry/r1"] != "pw" {
		t.Errorf("stored %v", bao.kv)
	}
	// Configured but unreachable is an error, never a quiet fallback to the state.
	bao.down = true
	if path, err := c.ctrl.StoreRegistryPassword(ctx, "r2", "pw"); err == nil || path != "" {
		t.Errorf("unreachable OpenBao: %q, %v; want an error", path, err)
	}
	bao.down = false
	c.ctrl.DeleteRegistryPassword(ctx, types.Registry{PasswordPath: path})
	if _, ok := bao.kv["orchestrator/registry/r1"]; ok {
		t.Error("the password was not deleted from OpenBao")
	}
}
