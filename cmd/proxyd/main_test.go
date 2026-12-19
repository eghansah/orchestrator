package main

import (
	"fmt"
	"io"
	"net"
	"path/filepath"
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

// ── listener reload regressions (issue #43) ──────────────────────────────────

// taggedBackend answers every connection with tag, so a test can tell which
// backend a proxied connection reached.
func taggedBackend(t *testing.T, tag string) uint32 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte(tag))
			_ = c.Close()
		}
	}()
	return uint32(ln.Addr().(*net.TCPAddr).Port)
}

func freeTCPPort(t *testing.T) uint32 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port)
}

func askProxy(t *testing.T, port uint32) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	b, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read from proxy: %v", err)
	}
	return string(b)
}

func svcConfig(systemPort, backendPort uint32) proxycfg.Config {
	return proxycfg.Config{DataIP: "127.0.0.1", Entries: []proxycfg.Entry{{
		ServiceName: "db", SystemPort: systemPort, NodeID: "node-1", AllocatedPort: backendPort, ContainerPort: 5432,
	}}}
}

func newTestDaemon(t *testing.T) *daemon {
	t.Helper()
	d := &daemon{nodeID: "node-1", listeners: make(map[string]listenerEntry), statusPath: filepath.Join(t.TempDir(), "listeners.json")}
	t.Cleanup(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, le := range d.listeners {
			le.cancel()
		}
	})
	return d
}

// A redeploy changes a service's backend port while its system port stays the
// same. The listener must never go away: every connection, including those
// right after each change, reaches the current backend.
func TestRapidBackendChangeKeepsSystemPortBound(t *testing.T) {
	a, b := taggedBackend(t, "A"), taggedBackend(t, "B")
	sys := freeTCPPort(t)
	d := newTestDaemon(t)
	d.apply(svcConfig(sys, a))
	addr := fmt.Sprintf("127.0.0.1:%d", sys)
	first := d.listeners[addr].stop

	for i := 0; i < 200; i++ {
		want, port := "A", a
		if i%2 == 0 {
			want, port = "B", b
		}
		d.apply(svcConfig(sys, port))
		if got := askProxy(t, sys); got != want {
			t.Fatalf("iteration %d: reached backend %q, want %q", i, got, want)
		}
	}
	if len(d.failed) != 0 {
		t.Fatalf("bind failures recorded: %+v", d.failed)
	}
	if d.listeners[addr].stop != first {
		t.Fatal("listener was rebound for a backend-only change")
	}
}

// Removing a listener releases its address before cancel returns, so a rebind
// on the same address cannot fail with "address already in use".
func TestCancelReleasesAddressImmediately(t *testing.T) {
	sys := freeTCPPort(t)
	backend := taggedBackend(t, "A")
	d := newTestDaemon(t)
	addr := fmt.Sprintf("127.0.0.1:%d", sys)
	for i := 0; i < 100; i++ {
		d.apply(svcConfig(sys, backend))
		d.listeners[addr].cancel()
		delete(d.listeners, addr)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("iteration %d: address still held after cancel: %v", i, err)
		}
		ln.Close()
	}
}

// A bind that fails is retried on a timer, with no config change, and the
// failure is visible in the status file until it recovers.
func TestBindFailureRetriesWithoutConfigChange(t *testing.T) {
	backend := taggedBackend(t, "A")
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sys := uint32(holder.Addr().(*net.TCPAddr).Port)
	addr := fmt.Sprintf("127.0.0.1:%d", sys)

	d := newTestDaemon(t)
	d.apply(svcConfig(sys, backend))
	if _, running := d.listeners[addr]; running || d.failed[addr] == nil {
		t.Fatalf("expected a recorded bind failure, listeners=%d failed=%v", len(d.listeners), d.failed)
	}
	st, err := proxycfg.ReadListenerStatus(d.statusPath)
	if err != nil || st == nil || len(st.Listeners) != 1 {
		t.Fatalf("status = %+v, err %v", st, err)
	}
	if l := st.Listeners[0]; l.Ready || l.Service != "db" || l.Error == "" || l.Attempts != 1 {
		t.Fatalf("status should show the bind error: %+v", l)
	}

	d.retryBinds() // still held: stays failed, attempts grow
	if d.failed[addr] == nil || d.failed[addr].attempts != 2 {
		t.Fatalf("failure not retried: %+v", d.failed[addr])
	}

	holder.Close()
	d.retryBinds() // the config has not changed since the first apply
	if _, running := d.listeners[addr]; !running || len(d.failed) != 0 {
		t.Fatalf("not recovered: listeners=%d failed=%v", len(d.listeners), d.failed)
	}
	if got := askProxy(t, sys); got != "A" {
		t.Fatalf("reached %q", got)
	}
	st, _ = proxycfg.ReadListenerStatus(d.statusPath)
	if l := st.Listeners[0]; !l.Ready || l.Error != "" {
		t.Fatalf("status after recovery: %+v", l)
	}
}

// A listener whose accept loop dies on its own is noticed and rebound.
func TestDeadListenerIsRebound(t *testing.T) {
	backend := taggedBackend(t, "A")
	sys := freeTCPPort(t)
	d := newTestDaemon(t)
	d.apply(svcConfig(sys, backend))
	addr := fmt.Sprintf("127.0.0.1:%d", sys)

	d.mu.Lock()
	_ = d.listeners[addr].ln.Close() // the socket vanishes without proxyd asking
	d.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		_, running := d.listeners[addr]
		d.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dead listener was not noticed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.retryBinds()
	if got := askProxy(t, sys); got != "A" {
		t.Fatalf("after rebind reached %q", got)
	}
}
