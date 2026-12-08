package proxycfg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func minimalProxyState() internraft.ClusterState {
	return internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"wl-1": {
				ID:              "wl-1",
				Container:       &types.ContainerSpec{Name: "api"},
				NodeID:          "node-1",
				PortAllocations: []types.PortAllocation{{ContainerPort: 9090, AllocatedPort: 34000}},
			},
			"wl-2": {
				ID:              "wl-2",
				Container:       &types.ContainerSpec{Name: "web"},
				NodeID:          "node-1",
				PortAllocations: []types.PortAllocation{{ContainerPort: 8080, AllocatedPort: 34001}},
			},
		},
		Nodes: map[string]types.Node{
			"node-1": {ID: "node-1", DataIP: "10.0.0.5"},
		},
		Services: map[string]types.Service{
			"svc-1": {
				ID:            "svc-1",
				Name:          "api",
				ContainerFQDN: "api",
				ContainerPort: 9090,
				SystemPort:    40000,
			},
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

func writeWithMeshAndLoad(t *testing.T, state internraft.ClusterState, meshEntries []MeshEntry) Config {
	t.Helper()
	dir := t.TempDir()
	if err := WriteWithMesh(dir, "node-1", "10.0.0.5", ":5353", state, meshEntries); err != nil {
		t.Fatalf("WriteWithMesh failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "proxy", "config.json"))
	if err != nil {
		t.Fatalf("reading written config: %v", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal written config: %v", err)
	}
	return cfg
}

func entryByServiceName(t *testing.T, cfg Config, name string) Entry {
	t.Helper()
	for _, e := range cfg.Entries {
		if e.ServiceName == name {
			return e
		}
	}
	t.Fatalf("no entry named %q in %+v", name, cfg.Entries)
	return Entry{}
}

// TestWriteWithMeshServiceEntry confirms a Service entry gets MeshIPs/ContainerPort
// populated when meshEntries has a matching name.
func TestWriteWithMeshServiceEntry(t *testing.T) {
	state := minimalProxyState()
	meshEntries := []MeshEntry{
		{Name: "api", MeshIPs: []string{"100.64.1.2"}},
	}

	cfg := writeWithMeshAndLoad(t, state, meshEntries)

	e := entryByServiceName(t, cfg, "api")
	if e.ContainerPort != 9090 {
		t.Errorf("ContainerPort = %d, want 9090", e.ContainerPort)
	}
	if len(e.MeshIPs) != 1 || e.MeshIPs[0] != "100.64.1.2" {
		t.Errorf("MeshIPs = %v, want [100.64.1.2]", e.MeshIPs)
	}
	// Fallback fields must still be present.
	if e.NodeDataIP != "10.0.0.5" || e.SystemPort != 40000 || e.AllocatedPort != 34000 {
		t.Errorf("fallback fields not preserved: %+v", e)
	}
}

// TestWriteWithMeshIngressRuleEntry confirms an IngressRule entry gets
// MeshIPs/ContainerPort populated when meshEntries has a matching name.
func TestWriteWithMeshIngressRuleEntry(t *testing.T) {
	state := minimalProxyState()
	meshEntries := []MeshEntry{
		{Name: "web", MeshIPs: []string{"100.64.2.3", "100.64.2.4"}},
	}

	cfg := writeWithMeshAndLoad(t, state, meshEntries)

	e := entryByServiceName(t, cfg, "rule-1")
	if e.ContainerPort != 8080 {
		t.Errorf("ContainerPort = %d, want 8080", e.ContainerPort)
	}
	want := []string{"100.64.2.3", "100.64.2.4"}
	if len(e.MeshIPs) != len(want) {
		t.Fatalf("MeshIPs = %v, want %v", e.MeshIPs, want)
	}
	for i, ip := range want {
		if e.MeshIPs[i] != ip {
			t.Errorf("MeshIPs[%d] = %q, want %q", i, e.MeshIPs[i], ip)
		}
	}
	if e.NodeDataIP != "10.0.0.5" || e.SystemPort != 43000 || e.AllocatedPort != 34001 {
		t.Errorf("fallback fields not preserved: %+v", e)
	}
}

// TestWriteWithMeshNoMatchOrNilStaysEmpty confirms MeshIPs stays empty both
// when meshEntries has no matching name and when it is nil entirely (cold
// start / before the first mesh poll) — the fallback-forcing case.
func TestWriteWithMeshNoMatchOrNilStaysEmpty(t *testing.T) {
	state := minimalProxyState()

	t.Run("no match", func(t *testing.T) {
		meshEntries := []MeshEntry{{Name: "unrelated", MeshIPs: []string{"100.64.9.9"}}}
		cfg := writeWithMeshAndLoad(t, state, meshEntries)
		e := entryByServiceName(t, cfg, "api")
		if len(e.MeshIPs) != 0 {
			t.Errorf("MeshIPs = %v, want empty", e.MeshIPs)
		}
	})

	t.Run("nil meshEntries", func(t *testing.T) {
		cfg := writeWithMeshAndLoad(t, state, nil)
		e := entryByServiceName(t, cfg, "api")
		if len(e.MeshIPs) != 0 {
			t.Errorf("MeshIPs = %v, want empty", e.MeshIPs)
		}
		e2 := entryByServiceName(t, cfg, "rule-1")
		if len(e2.MeshIPs) != 0 {
			t.Errorf("MeshIPs = %v, want empty", e2.MeshIPs)
		}
	})
}

func TestReplicaGroupServiceUsesReplicaNodes(t *testing.T) {
	state := minimalProxyState()
	state.Workloads = map[string]types.Workload{
		"p": {ID: "p", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "web", Replicas: 2}},
		"p-r0": {ID: "p-r0", Kind: types.KindContainer, GroupName: "web", NodeID: "node-1", Phase: types.PhaseRunning,
			Container:       &types.ContainerSpec{Name: "web-0", Replicas: 1},
			PortAllocations: []types.PortAllocation{{ContainerPort: 8080, AllocatedPort: 34001}}},
		"p-r1": {ID: "p-r1", Kind: types.KindContainer, GroupName: "web", NodeID: "node-2", Phase: types.PhaseRunning,
			Container:       &types.ContainerSpec{Name: "web-1", Replicas: 1},
			PortAllocations: []types.PortAllocation{{ContainerPort: 8080, AllocatedPort: 34002}}},
	}
	state.Nodes["node-1"] = types.Node{ID: "node-1", DataIP: "10.0.0.5", Status: types.NodeHealthy}
	state.Nodes["node-2"] = types.Node{ID: "node-2", DataIP: "10.0.0.6", Status: types.NodeHealthy}
	state.Services = map[string]types.Service{"svc": {ID: "svc", Name: "web", ContainerFQDN: "web", ContainerPort: 8080, SystemPort: 40000}}
	state.IngressRules = nil

	cfg := writeWithMeshAndLoad(t, state, nil)
	e := entryByServiceName(t, cfg, "web")
	if e.NodeID != "node-1" || e.AllocatedPort != 34001 || len(e.NodeDataIPs) != 2 ||
		e.NodeDataIPs[0] != "10.0.0.5" || e.NodeDataIPs[1] != "10.0.0.6" {
		t.Fatalf("local replica service entry = %+v", e)
	}
	remote, _, _, ok := serviceTarget(state, state.Workloads["p"], "node-2", 8080)
	if !ok || remote.NodeID != "node-2" || allocatedPortFor(remote.PortAllocations, 8080) != 34002 {
		t.Fatalf("second node did not select its local replica: %+v, %v", remote, ok)
	}
	missing, _, _, ok := serviceTarget(state, state.Workloads["p"], "node-3", 8080)
	if !ok || missing.NodeID != "node-1" {
		t.Fatalf("node without a replica did not select a remote endpoint: %+v, %v", missing, ok)
	}

	child := state.Workloads["p-r0"]
	child.Phase = types.PhaseRemoving
	state.Workloads["p-r0"] = child
	cfg = writeWithMeshAndLoad(t, state, nil)
	e = entryByServiceName(t, cfg, "web")
	if len(e.NodeDataIPs) != 1 || e.NodeDataIPs[0] != "10.0.0.6" {
		t.Fatalf("removing replica remained in service DNS: %+v", e)
	}
}
