package raft

import (
	"crypto/tls"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

type tlsNode struct {
	id, addr, dir string
	cert          tls.Certificate
	peer          *Peer
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func newTLSNode(t *testing.T, id string) *tlsNode {
	t.Helper()
	dir := t.TempDir()
	cert, err := tlsutil.LoadOrCreate(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	return &tlsNode{id: id, addr: freeAddr(t), dir: dir, cert: cert}
}

func (n *tlsNode) start(t *testing.T, bootstrap bool) {
	t.Helper()
	p, err := NewPeer(Config{NodeID: n.id, BindAddr: n.addr, DataDir: filepath.Join(n.dir, "raft"), Bootstrap: bootstrap, TLSCert: &n.cert})
	if err != nil {
		t.Fatalf("start %s: %v", n.id, err)
	}
	n.peer = p
	t.Cleanup(func() { _ = p.Shutdown() })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func leaderOf(nodes ...*tlsNode) *tlsNode {
	for _, n := range nodes {
		if n.peer != nil && n.peer.IsLeader() {
			return n
		}
	}
	return nil
}

// Three peers over the mutual-TLS transport: bootstrap, admit two members
// in the join order the gRPC path uses, replicate, then lose the leader and
// elect a new one.
func TestRaftOverMutualTLS(t *testing.T) {
	n1, n2, n3 := newTLSNode(t, "n1"), newTLSNode(t, "n2"), newTLSNode(t, "n3")
	n1.start(t, true)
	eventually(t, "n1 to lead", n1.peer.IsLeader)
	for _, n := range []*tlsNode{n1, n2, n3} {
		if err := n1.peer.RegisterNode(types.Node{ID: n.id, Address: n.addr, Status: types.NodeHealthy, TLSCert: tlsutil.CertDER(n.cert)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []*tlsNode{n2, n3} {
		n.start(t, false)
		// What the joining node learns from its authenticated heartbeat.
		if err := n.peer.TrustPeerCert(tlsutil.CertDER(n1.cert)); err != nil {
			t.Fatal(err)
		}
		if err := n1.peer.AddVoter(n.id, n.addr); err != nil {
			t.Fatalf("add voter %s: %v", n.id, err)
		}
	}

	wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhasePending, Container: &types.ContainerSpec{Name: "web", Image: "nginx"}}
	if err := n1.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	for _, n := range []*tlsNode{n2, n3} {
		eventually(t, n.id+" to replicate", func() bool { _, ok := n.peer.State().Workloads["w1"]; return ok })
	}

	_ = n1.peer.Shutdown()
	n1.peer = nil
	eventually(t, "a new leader", func() bool { return leaderOf(n2, n3) != nil })
	if err := leaderOf(n2, n3).peer.ApplyWorkload(types.Workload{ID: "w2", Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: "api", Image: "nginx"}}); err != nil {
		t.Fatalf("apply on new leader: %v", err)
	}
}

// A peer whose certificate is neither pinned in state nor trusted locally is
// refused at the transport, in both directions.
func TestRaftTLSRefusesUnknownPeer(t *testing.T) {
	n1 := newTLSNode(t, "n1")
	n1.start(t, true)
	eventually(t, "n1 to lead", n1.peer.IsLeader)

	rogueCert, err := tlsutil.LoadOrCreate(t.TempDir(), "rogue")
	if err != nil {
		t.Fatal(err)
	}
	trustAll := func([]byte) bool { return true }
	rogue, err := newTLSStreamLayer("127.0.0.1:0", &net.TCPAddr{}, rogueCert, trustAll, revokeNone)
	if err != nil {
		t.Fatal(err)
	}
	defer rogue.Close()

	// Inbound: n1 rejects the rogue's client certificate. Under TLS 1.3 the
	// alert arrives after the client's side of the handshake completes.
	conn, err := rogue.Dial(hraft.ServerAddress(n1.addr), 2*time.Second)
	if err == nil {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Read(make([]byte, 1))
		conn.Close()
	}
	if err == nil {
		t.Fatal("n1 accepted a raft connection from an unpinned certificate")
	}

	// Outbound: a dialer with n1's trust rejects a server with an unpinned
	// certificate.
	stream, err := newTLSStreamLayer(freeAddr(t), &net.TCPAddr{}, n1.cert, func(der []byte) bool { return pinnedIn(n1.peer.State(), der) || n1.peer.trust.contains(der) }, revokeNone)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	go func() {
		c, err := rogue.Accept()
		if err == nil {
			_, _ = c.Read(make([]byte, 1))
			c.Close()
		}
	}()
	if c, err := stream.Dial(hraft.ServerAddress(rogue.Listener.Addr().String()), 2*time.Second); err == nil {
		c.Close()
		t.Fatal("dialer accepted a server with an unpinned certificate")
	}
}

// Trusted certificates survive a restart (a follower restored from an old
// snapshot must still accept members it saw before).
func TestTrustStorePersists(t *testing.T) {
	dir := t.TempDir()
	ts, err := openTrustStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.add([]byte("cert-a"), []byte("cert-b"), nil); err != nil {
		t.Fatal(err)
	}
	reopened, err := openTrustStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.contains([]byte("cert-a")) || !reopened.contains([]byte("cert-b")) || reopened.contains([]byte("cert-c")) {
		t.Fatalf("reopened store = %v", reopened.certs)
	}
}

func revokeNone([]byte) bool { return false }

// Raft keeps connections open, so removal must cut one that already exists.
func TestRevocationClosesAnOpenRaftConnection(t *testing.T) {
	serverCert, err := tlsutil.LoadOrCreate(t.TempDir(), "server")
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := tlsutil.LoadOrCreate(t.TempDir(), "client")
	if err != nil {
		t.Fatal(err)
	}
	trustAll := func([]byte) bool { return true }
	var removed atomic.Bool
	server, err := newTLSStreamLayer("127.0.0.1:0", &net.TCPAddr{}, serverCert, trustAll, func([]byte) bool { return removed.Load() })
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := newTLSStreamLayer("127.0.0.1:0", &net.TCPAddr{}, clientCert, trustAll, revokeNone)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	reads := make(chan error)
	go func() {
		conn, err := server.Accept()
		if err != nil {
			reads <- err
			return
		}
		defer conn.Close()
		for range 2 {
			_, err := conn.Read(make([]byte, 1))
			reads <- err
		}
	}()
	conn, err := client.Dial(hraft.ServerAddress(server.Listener.Addr().String()), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := <-reads; err != nil {
		t.Fatalf("read before removal: %v", err)
	}
	removed.Store(true)
	if _, err := conn.Write([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := <-reads; err == nil {
		t.Fatal("a removed peer's open connection still delivered data")
	}
}
