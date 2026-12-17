package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	testJoinToken  = "join-secret"
	testAdminToken = "admin-secret"
)

// authNodeServer serves the real Heartbeat and leaves every other NodeService
// method unimplemented: a call that gets past authentication answers
// Unimplemented, one that is stopped answers Unauthenticated.
type authNodeServer struct {
	gen.UnimplementedNodeServiceServer
	ns *nodeServer
}

func (s authNodeServer) Heartbeat(ctx context.Context, req *gen.HeartbeatRequest) (*gen.HeartbeatResponse, error) {
	return s.ns.Heartbeat(ctx, req)
}

type authFixture struct {
	addr       string
	peer       *internraft.Peer
	serverCert tls.Certificate
	pinned     tls.Certificate // registered as node "node-a"
	stranger   tls.Certificate // valid TLS cert, never registered
}

func newCert(t *testing.T, nodeID string) tls.Certificate {
	t.Helper()
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), nodeID)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return cert
}

func startAuthFixture(t *testing.T, joinToken string) *authFixture {
	t.Helper()
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatalf("start raft: %v", err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })

	f := &authFixture{
		peer:       peer,
		serverCert: newCert(t, "leader"),
		pinned:     newCert(t, "node-a"),
		stranger:   newCert(t, "stranger"),
	}
	if err := peer.RegisterNode(types.Node{ID: "node-a", Address: "node-a:7946", TLSCert: tlsutil.CertDER(f.pinned)}); err != nil {
		t.Fatalf("register node-a: %v", err)
	}

	ns := &nodeServer{peer: peer, joinToken: joinToken, ownCertDER: tlsutil.CertDER(f.serverCert)}
	srv := newGRPCServer(f.serverCert, pinnedInState(peer), testAdminToken,
		authNodeServer{ns: ns}, gen.UnimplementedControlServiceServer{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	f.addr = lis.Addr().String()
	return f
}

// dial connects with the given client certificate, or none when cert is nil.
func (f *authFixture) dial(t *testing.T, cert *tls.Certificate) *grpc.ClientConn {
	t.Helper()
	tlsCfg := &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test client, server identity irrelevant
	if cert != nil {
		tlsCfg = tlsutil.ClientTLSConfig(*cert, tlsutil.CertDER(f.serverCert))
	}
	conn, err := grpc.NewClient(f.addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func callUnary(ctx context.Context, conn *grpc.ClientConn, method string) error {
	return conn.Invoke(ctx, method, &emptypb.Empty{}, &emptypb.Empty{})
}

func callStream(ctx context.Context, conn *grpc.ClientConn, desc grpc.StreamDesc, method string) error {
	stream, err := conn.NewStream(ctx, &desc, method)
	if err != nil {
		return err
	}
	_ = stream.SendMsg(&emptypb.Empty{})
	_ = stream.CloseSend()
	return stream.RecvMsg(&emptypb.Empty{})
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestNodeServiceSurfaceRequiresPinnedCert walks the generated NodeService
// descriptor so a newly added method cannot silently bypass authentication.
func TestNodeServiceSurfaceRequiresPinnedCert(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	clients := map[string]*grpc.ClientConn{
		"no cert":       f.dial(t, nil),
		"unpinned cert": f.dial(t, &f.stranger),
		"pinned cert":   f.dial(t, &f.pinned),
	}
	svc := gen.NodeService_ServiceDesc.ServiceName

	// Widening the exemption must be a deliberate change to this test.
	if len(tlsutil.NodeServiceUnauthenticated) != 1 {
		t.Errorf("NodeServiceUnauthenticated = %v, want only Heartbeat", tlsutil.NodeServiceUnauthenticated)
	}
	if _, ok := tlsutil.NodeServiceUnauthenticated["/"+svc+"/Heartbeat"]; !ok {
		t.Errorf("Heartbeat is not exempt; nodes could not join")
	}

	check := func(method string, call func(conn *grpc.ClientConn) error) {
		_, exempt := tlsutil.NodeServiceUnauthenticated[method]
		for name, conn := range clients {
			err := call(conn)
			want := codes.Unauthenticated
			if name == "pinned cert" {
				want = codes.Unimplemented
			}
			if exempt {
				continue // Heartbeat authenticates itself; covered below
			}
			if got := status.Code(err); got != want {
				t.Errorf("%s with %s: code = %v (%v), want %v", method, name, got, err, want)
			}
		}
	}
	for _, m := range gen.NodeService_ServiceDesc.Methods {
		method := "/" + svc + "/" + m.MethodName
		check(method, func(conn *grpc.ClientConn) error { return callUnary(testCtx(t), conn, method) })
	}
	for _, sd := range gen.NodeService_ServiceDesc.Streams {
		method := "/" + svc + "/" + sd.StreamName
		desc := grpc.StreamDesc{StreamName: sd.StreamName, ServerStreams: sd.ServerStreams, ClientStreams: sd.ClientStreams}
		check(method, func(conn *grpc.ClientConn) error { return callStream(testCtx(t), conn, desc, method) })
	}
}

func TestControlServiceSurfaceRequiresToken(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	conn := f.dial(t, nil) // CLI clients present no node certificate
	svc := gen.ControlService_ServiceDesc.ServiceName

	tokens := map[string]codes.Code{
		"":             codes.Unauthenticated,
		"wrong":        codes.Unauthenticated,
		testAdminToken: codes.Unimplemented,
	}
	for _, m := range gen.ControlService_ServiceDesc.Methods {
		method := "/" + svc + "/" + m.MethodName
		for token, want := range tokens {
			ctx := testCtx(t)
			if token != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			}
			if got := status.Code(callUnary(ctx, conn, method)); got != want {
				t.Errorf("%s with token %q: code = %v, want %v", method, token, got, want)
			}
		}
	}
	if len(gen.ControlService_ServiceDesc.Streams) != 0 {
		t.Errorf("ControlService has streaming methods; extend this test to cover them")
	}
}

func heartbeat(t *testing.T, conn *grpc.ClientConn, req *gen.HeartbeatRequest) error {
	t.Helper()
	_, err := gen.NewNodeServiceClient(conn).Heartbeat(testCtx(t), req)
	return err
}

func TestHeartbeatJoinBindsPresentedCert(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	newcomer := newCert(t, "node-b")
	conn := f.dial(t, &newcomer)
	der := tlsutil.CertDER(newcomer)

	// Invalid token is refused and the node is not registered.
	err := heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946", JoinToken: "wrong", TlsCert: der})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("invalid token: code = %v, want Unauthenticated", status.Code(err))
	}
	if _, ok := f.peer.State().Nodes["node-b"]; ok {
		t.Fatal("node registered despite invalid token")
	}

	// Claiming a certificate other than the presented one is refused.
	err = heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946", JoinToken: testJoinToken, TlsCert: tlsutil.CertDER(f.stranger)})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("mismatched tls_cert: code = %v, want Unauthenticated", status.Code(err))
	}

	// An older build is not admitted: it would drop state it does not know.
	err = heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946", JoinToken: testJoinToken, TlsCert: der})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("older node: code = %v, want FailedPrecondition", status.Code(err))
	}

	// A valid join registers the presented cert, which then unlocks protected RPCs.
	if err := heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946", JoinToken: testJoinToken, TlsCert: der, ProtocolVersion: types.ProtocolVersion}); err != nil {
		t.Fatalf("valid join: %v", err)
	}
	node, ok := f.peer.State().Nodes["node-b"]
	if !ok || string(node.TLSCert) != string(der) {
		t.Fatal("node-b not registered with its presented certificate")
	}
	err = callUnary(testCtx(t), f.dial(t, &newcomer), "/orchestrator.NodeService/PlaceWorkload")
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("PlaceWorkload after join: code = %v, want Unimplemented (authorized)", status.Code(err))
	}
}

func TestHeartbeatRejectsImpersonationOfKnownNode(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	conn := f.dial(t, &f.stranger)
	err := heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: "node-a", Address: "node-a:7946", JoinToken: testJoinToken})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("impersonating node-a: code = %v, want Unauthenticated", status.Code(err))
	}

	// The real node-a still heartbeats.
	if err := heartbeat(t, f.dial(t, &f.pinned), &gen.HeartbeatRequest{NodeId: "node-a", Address: "node-a:7946", JoinToken: testJoinToken}); err != nil {
		t.Fatalf("node-a heartbeat: %v", err)
	}
}

func TestHeartbeatWithoutJoinTokenAdmitsNobody(t *testing.T) {
	f := startAuthFixture(t, "")
	newcomer := newCert(t, "node-b")
	err := heartbeat(t, f.dial(t, &newcomer), &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("join without configured token: code = %v, want PermissionDenied", status.Code(err))
	}
	if _, ok := f.peer.State().Nodes["node-b"]; ok {
		t.Fatal("node admitted by a leader with no join token")
	}

	// Already-registered nodes keep heartbeating.
	if err := heartbeat(t, f.dial(t, &f.pinned), &gen.HeartbeatRequest{NodeId: "node-a", Address: "node-a:7946"}); err != nil {
		t.Fatalf("node-a heartbeat: %v", err)
	}
}

func TestHeartbeatRequiresClientCert(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	err := heartbeat(t, f.dial(t, nil), &gen.HeartbeatRequest{NodeId: "node-b", Address: "b:7946", JoinToken: testJoinToken})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("certless heartbeat: code = %v, want Unauthenticated", status.Code(err))
	}
}

func TestHeartbeatRefreshesKnownNodeMeshIdentity(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	n := f.peer.State().Nodes["node-a"]
	n.Status = types.NodeDraining
	if err := f.peer.RegisterNode(n); err != nil {
		t.Fatal(err)
	}
	subnet := f.peer.State().Nodes["node-a"].MeshSubnet
	conn := f.dial(t, &f.pinned)
	key := func(b byte) string {
		k := make([]byte, 32)
		k[0] = b
		return base64.StdEncoding.EncodeToString(k)
	}
	req := func(pub, ep string) *gen.HeartbeatRequest {
		return &gen.HeartbeatRequest{NodeId: "node-a", Address: "node-a:7946", JoinToken: testJoinToken,
			TlsCert: tlsutil.CertDER(f.pinned), MeshPubKey: pub, MeshEndpoint: ep}
	}
	if err := heartbeat(t, conn, req(key(1), "198.51.100.7:51820")); err != nil {
		t.Fatal(err)
	}
	got := f.peer.State().Nodes["node-a"]
	if got.MeshPubKey != key(1) || got.MeshEndpoint != "198.51.100.7:51820" || got.MeshSubnet != subnet || got.Status != types.NodeDraining {
		t.Fatalf("after update: %+v", got)
	}
	// Key change (e.g. recovered from a restored backup) is applied too.
	if err := heartbeat(t, conn, req(key(2), "198.51.100.7:51820")); err != nil {
		t.Fatal(err)
	}
	if got := f.peer.State().Nodes["node-a"]; got.MeshPubKey != key(2) {
		t.Fatalf("changed key not applied: %+v", got)
	}
	index := f.peer.AppliedIndex()
	for _, tc := range []struct {
		pub, ep string
		code    codes.Code
	}{
		{key(2), "198.51.100.7:51820", codes.OK}, // unchanged: no write
		{"", "", codes.OK},                       // older sender: no update
		{key(3), "", codes.InvalidArgument},
		{"not-a-key", "198.51.100.7:51820", codes.InvalidArgument},
		{key(3), "198.51.100.7:80", codes.InvalidArgument},
	} {
		if err := heartbeat(t, conn, req(tc.pub, tc.ep)); status.Code(err) != tc.code {
			t.Errorf("pub=%q ep=%q: err=%v, want %v", tc.pub, tc.ep, err, tc.code)
		}
	}
	if f.peer.AppliedIndex() != index {
		t.Fatal("unchanged, absent or invalid facts wrote to Raft")
	}
	if got := f.peer.State().Nodes["node-a"]; got.MeshPubKey != key(2) || got.MeshEndpoint != "198.51.100.7:51820" {
		t.Fatalf("rejected facts changed state: %+v", got)
	}
	// Another node's certificate cannot rewrite node-a's identity.
	if err := heartbeat(t, f.dial(t, &f.stranger), &gen.HeartbeatRequest{NodeId: "node-a", Address: "node-a:7946",
		JoinToken: testJoinToken, MeshPubKey: key(9), MeshEndpoint: "203.0.113.1:51820"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("impersonation: %v", err)
	}
	if got := f.peer.State().Nodes["node-a"]; got.MeshPubKey != key(2) {
		t.Fatalf("impersonator changed identity: %+v", got)
	}
}

// The join token must not readmit a removed node, under its old name or a new one.
func TestRemovedNodeIsRefused(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	if err := f.peer.RemoveNodes([]string{"node-a"}, time.Now()); err != nil {
		t.Fatalf("remove: %v", err)
	}
	conn := f.dial(t, &f.pinned)
	for _, id := range []string{"node-a", "renamed"} {
		err := heartbeat(t, conn, &gen.HeartbeatRequest{NodeId: id, Address: "a:7946", JoinToken: testJoinToken, ProtocolVersion: types.ProtocolVersion})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: code = %v, want PermissionDenied", id, status.Code(err))
		}
	}
	err := callUnary(testCtx(t), f.dial(t, &f.pinned), "/orchestrator.NodeService/PlaceWorkload")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("removed node called PlaceWorkload: %v", err)
	}
}
