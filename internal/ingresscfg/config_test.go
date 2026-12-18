package ingresscfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/meshidx"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func minimalIngressState() internraft.ClusterState {
	return internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"wl-1": {
				ID:        "wl-1",
				Container: &types.ContainerSpec{Name: "web"},
				NodeID:    "node-1",
			},
		},
		Nodes: map[string]types.Node{
			"node-1": {ID: "node-1", DataIP: "10.0.0.5"},
		},
		IngressRules: map[string]types.IngressRule{
			"rule-1": {
				ID:            "rule-1",
				ContainerFQDN: "web",
				ContainerPort: 8080,
				SystemPort:    43000,
			},
		},
		Domains: map[string]types.Domain{},
	}
}

func writeAndLoad(t *testing.T, state internraft.ClusterState, meshEntries []meshidx.MeshEntry) Config {
	t.Helper()
	dir := t.TempDir()
	if err := Write(dir, state, meshEntries); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "ingress", "config.json"))
	if err != nil {
		t.Fatalf("reading written config: %v", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal written config: %v", err)
	}
	return cfg
}

func TestWriteCarriesResponseTimeout(t *testing.T) {
	state := minimalIngressState()
	rule := state.IngressRules["rule-1"]
	rule.ResponseTimeoutSeconds = 120
	state.IngressRules["rule-1"] = rule

	cfg := writeAndLoad(t, state, nil)
	if len(cfg.Backends) != 1 || cfg.Backends[0].ResponseTimeoutSeconds != 120 {
		t.Fatalf("response timeout lost in ingress config: %+v", cfg.Backends)
	}
}

func TestWriteCarriesIngressTLSPolicy(t *testing.T) {
	state := minimalIngressState()
	policy := types.DefaultIngressTLSPolicy()
	policy.MinVersion = "TLSv1.3"
	policy.HSTSMaxAge = 86400
	state.IngressTLSPolicy = &policy
	cfg := writeAndLoad(t, state, nil)
	if cfg.TLSPolicy != policy {
		t.Fatalf("TLS policy lost in ingress config: got %+v, want %+v", cfg.TLSPolicy, policy)
	}
}

func TestWriteUsesRegisteredTLSForHostOnlyRule(t *testing.T) {
	state := minimalIngressState()
	rule := state.IngressRules["rule-1"]
	rule.Host = "APP.EXAMPLE.COM"
	state.IngressRules[rule.ID] = rule
	state.Domains["domain-1"] = types.Domain{
		ID: "domain-1", Name: "app.example.com", TLSCert: "cert", TLSKey: "key", Enabled: true,
	}

	cfg := writeAndLoad(t, state, nil)
	if len(cfg.Backends) != 1 || cfg.Backends[0].Host != "app.example.com" || cfg.Backends[0].TLSCert != "cert" || cfg.Backends[0].TLSKey != "key" {
		t.Fatalf("host-only route did not inherit the registered domain certificate: %+v", cfg.Backends)
	}

	domain := state.Domains["domain-1"]
	domain.Enabled = false
	state.Domains[domain.ID] = domain
	cfg = writeAndLoad(t, state, nil)
	if len(cfg.Backends) != 1 || cfg.Backends[0].TLSCert != "" || cfg.Backends[0].TLSKey != "" {
		t.Fatalf("disabled domain supplied a certificate: %+v", cfg.Backends)
	}
}

// TestWriteMeshIPsPopulatedOnMatch confirms that when meshEntries contains an
// entry whose Name matches the workload's mesh-index name (GroupName, or
// Name() for non-replicated workloads), the resulting Backend carries the
// mesh IPs and ContainerPort.
func TestWriteMeshIPsPopulatedOnMatch(t *testing.T) {
	state := minimalIngressState()
	meshEntries := []meshidx.MeshEntry{
		{Name: "web", MeshIPs: []string{"100.64.1.2", "100.64.1.3"}},
	}

	cfg := writeAndLoad(t, state, meshEntries)

	if len(cfg.Backends) != 1 {
		t.Fatalf("expected 1 backend, got %d: %+v", len(cfg.Backends), cfg.Backends)
	}
	b := cfg.Backends[0]
	if b.ContainerPort != 8080 {
		t.Errorf("ContainerPort = %d, want 8080", b.ContainerPort)
	}
	want := []string{"100.64.1.2", "100.64.1.3"}
	if len(b.MeshIPs) != len(want) {
		t.Fatalf("MeshIPs = %v, want %v", b.MeshIPs, want)
	}
	for i, ip := range want {
		if b.MeshIPs[i] != ip {
			t.Errorf("MeshIPs[%d] = %q, want %q", i, b.MeshIPs[i], ip)
		}
	}
	// The always-present fallback fields must still be populated.
	if b.NodeDataIP != "10.0.0.5" || b.SystemPort != 43000 {
		t.Errorf("fallback fields not preserved: NodeDataIP=%q SystemPort=%d", b.NodeDataIP, b.SystemPort)
	}
}

func TestWriteReplicaGroupRoutesThroughMesh(t *testing.T) {
	state := minimalIngressState()
	state.Workloads["wl-1"] = types.Workload{ID: "wl-1", Kind: types.KindContainer,
		Container: &types.ContainerSpec{Name: "web", Replicas: 2}}
	ips := []string{"100.64.1.2", "100.64.2.3"}
	cfg := writeAndLoad(t, state, []meshidx.MeshEntry{{Name: "web", MeshIPs: ips}})
	if len(cfg.Backends) != 1 || cfg.Backends[0].Unavailable || cfg.Backends[0].NodeDataIP != "" ||
		len(cfg.Backends[0].MeshIPs) != 2 {
		t.Fatalf("replica route = %+v", cfg.Backends)
	}

	cfg = writeAndLoad(t, state, nil)
	if len(cfg.Backends) != 1 || !cfg.Backends[0].Unavailable {
		t.Fatalf("unavailable replica route = %+v", cfg.Backends)
	}
}

// TestWriteMeshIPsEmptyOnNoMatch confirms that when meshEntries is non-nil but
// contains no entry for this workload's name, MeshIPs stays empty.
func TestWriteMeshIPsEmptyOnNoMatch(t *testing.T) {
	state := minimalIngressState()
	meshEntries := []meshidx.MeshEntry{
		{Name: "some-other-workload", MeshIPs: []string{"100.64.9.9"}},
	}

	cfg := writeAndLoad(t, state, meshEntries)

	if len(cfg.Backends) != 1 {
		t.Fatalf("expected 1 backend, got %d: %+v", len(cfg.Backends), cfg.Backends)
	}
	if len(cfg.Backends[0].MeshIPs) != 0 {
		t.Errorf("MeshIPs = %v, want empty (no name match)", cfg.Backends[0].MeshIPs)
	}
}

// TestWriteMeshIPsEmptyOnNilMeshEntries confirms the cold-start / pre-mesh-poll
// case: a nil meshEntries slice must not populate MeshIPs, forcing the
// fallback (NodeDataIP/SystemPort) path in ingressd.
func TestWriteMeshIPsEmptyOnNilMeshEntries(t *testing.T) {
	state := minimalIngressState()

	cfg := writeAndLoad(t, state, nil)

	if len(cfg.Backends) != 1 {
		t.Fatalf("expected 1 backend, got %d: %+v", len(cfg.Backends), cfg.Backends)
	}
	b := cfg.Backends[0]
	if len(b.MeshIPs) != 0 {
		t.Errorf("MeshIPs = %v, want empty (nil meshEntries)", b.MeshIPs)
	}
	if b.NodeDataIP != "10.0.0.5" || b.SystemPort != 43000 {
		t.Errorf("fallback fields not preserved: NodeDataIP=%q SystemPort=%d", b.NodeDataIP, b.SystemPort)
	}
}

func TestWriteCarriesPendingACMEChallenge(t *testing.T) {
	state := minimalIngressState() // the domain has no ingress rule yet
	token := "tok" + strings.Repeat("A", 40)
	auth := token + "." + strings.Repeat("B", 43)
	state.Domains["d1"] = types.Domain{ID: "d1", Name: "new.example.com", Enabled: true, CertificateSource: "acme", ACMEToken: token, ACMEKeyAuth: auth}
	state.Domains["d2"] = types.Domain{ID: "d2", Name: "off.example.com", Enabled: false, CertificateSource: "acme", ACMEToken: token, ACMEKeyAuth: auth}
	state.Domains["d3"] = types.Domain{ID: "d3", Name: "manual.example.com", Enabled: true, ACMEToken: token, ACMEKeyAuth: auth}
	state.Domains["d4"] = types.Domain{ID: "d4", Name: "evil.example.com", Enabled: true, CertificateSource: "acme", ACMEToken: token, ACMEKeyAuth: token + ".x\nhttp-request deny"}

	cfg := writeAndLoad(t, state, nil)
	want := []ACMEChallenge{{Host: "new.example.com", Token: token, KeyAuth: auth}}
	if !reflect.DeepEqual(cfg.ACMEChallenges, want) {
		t.Fatalf("challenges = %+v, want only the enabled ACME domain with a well-formed challenge: %+v", cfg.ACMEChallenges, want)
	}
}
