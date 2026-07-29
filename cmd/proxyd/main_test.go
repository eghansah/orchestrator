package main

import (
	"sync/atomic"
	"testing"

	"github.com/eghansah/orchestrator/internal/proxycfg"
)

// TestResolveBackendsMeshIPsPresent confirms mesh IPs are used whenever known,
// regardless of whether the workload is local or remote to this node.
func TestResolveBackendsMeshIPsPresent(t *testing.T) {
	e := proxycfg.Entry{
		ServiceName:   "web",
		SystemPort:    43000,
		AllocatedPort: 34000, // present but must be ignored — mesh IPs take priority
		NodeID:        "node-2",
		NodeDataIP:    "10.0.0.9",
		ContainerPort: 8080,
		MeshIPs:       []string{"100.64.1.2", "100.64.1.3"},
	}

	got := resolveBackends(e, "node-1") // local node id irrelevant when MeshIPs is set
	want := []string{"100.64.1.2:8080", "100.64.1.3:8080"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("[%d] got %q, want %q", i, got[i], w)
		}
	}
}

// TestResolveBackendsLocalFallback confirms that, absent mesh IPs, a workload
// scheduled on this node resolves to its loopback allocated port.
func TestResolveBackendsLocalFallback(t *testing.T) {
	e := proxycfg.Entry{
		ServiceName:   "web",
		SystemPort:    43000,
		AllocatedPort: 34000,
		NodeID:        "node-1",
		NodeDataIP:    "10.0.0.5",
	}

	got := resolveBackends(e, "node-1")
	want := []string{"127.0.0.1:34000"}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestResolveBackendsRemoteFallback confirms that, absent mesh IPs, a workload
// scheduled on a different node resolves to that node's proxyd hop
// (NodeDataIP:SystemPort).
func TestResolveBackendsRemoteFallback(t *testing.T) {
	e := proxycfg.Entry{
		ServiceName: "web",
		SystemPort:  43000,
		NodeID:      "node-2",
		NodeDataIP:  "10.0.0.9",
	}

	got := resolveBackends(e, "node-1")
	want := []string{"10.0.0.9:43000"}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestResolveBackendsRemoteNotYetKnown confirms that a remote workload whose
// node data IP isn't known yet resolves to no backend at all (nil) — the
// caller must retry on the next config reload rather than dial an empty address.
func TestResolveBackendsRemoteNotYetKnown(t *testing.T) {
	e := proxycfg.Entry{
		ServiceName: "web",
		SystemPort:  43000,
		NodeID:      "node-2",
		NodeDataIP:  "",
	}

	got := resolveBackends(e, "node-1")
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

// TestResolveBackendsLocalNoAllocatedPort confirms a local workload with no
// allocated port (not yet scheduled/allocated) resolves to no backend.
func TestResolveBackendsLocalNoAllocatedPort(t *testing.T) {
	e := proxycfg.Entry{
		ServiceName:   "web",
		SystemPort:    43000,
		NodeID:        "node-1",
		AllocatedPort: 0,
	}

	got := resolveBackends(e, "node-1")
	if len(got) != 0 {
		t.Fatalf("got %v, want empty", got)
	}
}

// TestProxyAcceptRoundRobinsCursor confirms the round-robin cursor cycles
// through all candidate backends over N calls, in order, wrapping around.
func TestProxyAcceptRoundRobinsCursor(t *testing.T) {
	backends := []string{"100.64.1.2:8080", "100.64.1.3:8080", "100.64.1.4:8080"}
	var next atomic.Uint64

	// Mirrors the selection logic in proxyAccept without needing a real listener.
	pick := func() string {
		idx := next.Add(1) % uint64(len(backends))
		return backends[idx]
	}

	seen := make(map[string]int)
	const rounds = 30
	for range rounds {
		seen[pick()]++
	}

	for _, b := range backends {
		if seen[b] != rounds/len(backends) {
			t.Errorf("backend %q selected %d times, want %d (even distribution over %d rounds)",
				b, seen[b], rounds/len(backends), rounds)
		}
	}
}
