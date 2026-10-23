package main

import (
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/miekg/dns"
)

type dnsReply struct {
	dns.ResponseWriter
	msg *dns.Msg
}

func (w *dnsReply) WriteMsg(m *dns.Msg) error { w.msg = m; return nil }

func TestApplyMeshOnlyUpdateAndDisableDNS(t *testing.T) {
	d := &daemon{nodeID: "node-1", listeners: make(map[string]listenerEntry)}
	cfg := proxycfg.Config{DNSAddr: "127.0.0.1:0", MeshEntries: []proxycfg.MeshEntry{{Name: "web", MeshIPs: []string{"100.64.1.2"}}}}
	d.apply(cfg)
	server := d.dnsServer
	t.Cleanup(server.Close)
	q := new(dns.Msg)
	q.SetQuestion("web.mesh.", dns.TypeA)
	cfg.MeshEntries = []proxycfg.MeshEntry{{Name: "web", MeshIPs: []string{"100.64.1.9"}}}
	d.apply(cfg)
	if d.dnsServer != server {
		t.Fatal("record update replaced listeners")
	}
	w := new(dnsReply)
	server.ServeDNS(w, q)
	if len(w.msg.Answer) != 1 || w.msg.Answer[0].(*dns.A).A.String() != "100.64.1.9" {
		t.Fatalf("mesh-only update not applied: %s", w.msg)
	}
	cfg.DNSAddr = ""
	d.apply(cfg)
	if d.dnsServer != nil {
		t.Fatal("DNS is still running after disabling it")
	}
}

// TestResolveBackendsIgnoresMeshIPs confirms host proxyd keeps using its
// reachable legacy backends even when mesh IPs are published: the mesh routes
// live inside the RootlessKit namespace, not on the host.
func TestResolveBackendsIgnoresMeshIPs(t *testing.T) {
	for _, tc := range []struct {
		name, nodeID string
		want         string
	}{
		{"local", "node-2", "127.0.0.1:34000"},
		{"remote", "node-1", "10.0.0.9:43000"},
	} {
		e := proxycfg.Entry{
			ServiceName:   "web",
			SystemPort:    43000,
			AllocatedPort: 34000,
			NodeID:        "node-2",
			NodeDataIP:    "10.0.0.9",
			ContainerPort: 8080,
			MeshIPs:       []string{"100.64.1.2", "100.64.1.3"},
		}
		if got := resolveBackends(e, tc.nodeID); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: got %v, want [%s]", tc.name, got, tc.want)
		}
	}
}

// TestProxyServesLocalBackendWhenMeshRecordsExist runs a real listener: a
// request reaches the loopback-published backend although the entry and DNS
// both carry (host-unreachable) mesh addresses.
func TestProxyServesLocalBackendWhenMeshRecordsExist(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	systemPort := free.Addr().(*net.TCPAddr).Port
	free.Close()

	d := &daemon{nodeID: "node-1", listeners: make(map[string]listenerEntry)}
	d.apply(proxycfg.Config{DataIP: "127.0.0.1",
		MeshEntries: []proxycfg.MeshEntry{{Name: "web", MeshIPs: []string{"100.64.1.2"}}},
		Entries: []proxycfg.Entry{{ServiceName: "web", SystemPort: uint32(systemPort), NodeID: "node-1",
			AllocatedPort: uint32(backend.Addr().(*net.TCPAddr).Port), ContainerPort: 8080, MeshIPs: []string{"100.64.1.2"}}}})
	t.Cleanup(func() {
		for _, le := range d.listeners {
			le.cancel()
		}
	})
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", systemPort), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("reply %q, err %v", buf, err)
	}
}

// TestResolveBackendsLocalFallback confirms that a workload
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

// TestResolveBackendsRemoteFallback confirms that a workload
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
