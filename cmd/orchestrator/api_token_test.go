package main

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/apitoken"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

// TestAPITokensOverGRPC drives the real interceptors with tokens stored in a
// real (in-memory) Raft peer: admin and read-only roles, revocation, and the
// static admin token alongside.
func TestAPITokensOverGRPC(t *testing.T) {
	const static = "static-admin-token-static-admin-token"
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })

	lookup := func(presented string) string {
		st := peer.State()
		if tok, ok := apitoken.Verify(st.APITokens, st.Users, presented, time.Now()); ok {
			return tok.Role
		}
		return ""
	}
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	srv := newGRPCServerWithTokens(cert, func([]byte) bool { return false }, static, lookup,
		gen.UnimplementedNodeServiceServer{}, gen.UnimplementedControlServiceServer{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(credentials.NewTLS(tlsutil.ClientTLSConfig(cert, tlsutil.CertDER(cert)))))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	code := func(token, method string) codes.Code {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		return status.Code(conn.Invoke(ctx, "/orchestrator.ControlService/"+method, &gen.ListNodesRequest{}, &gen.ListNodesResponse{}))
	}
	mint := func(role string) (types.APIToken, string) {
		rec, secret, err := apitoken.New("t-"+role, role, "admin", "", time.Hour, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.ApplyAPIToken(rec); err != nil {
			t.Fatal(err)
		}
		return rec, secret
	}
	admin, adminSecret := mint(types.TokenRoleAdmin)
	_, readerSecret := mint(types.TokenRoleReadOnly)

	// Past authentication every call reaches the (unimplemented) handler.
	if got := code(adminSecret, "ListNodes"); got != codes.Unimplemented {
		t.Errorf("admin token, read method = %v", got)
	}
	if got := code(adminSecret, "DrainNode"); got != codes.Unimplemented {
		t.Errorf("admin token, write method = %v", got)
	}
	if got := code(readerSecret, "ListNodes"); got != codes.Unimplemented {
		t.Errorf("read-only token, read method = %v", got)
	}
	if got := code(readerSecret, "DrainNode"); got != codes.PermissionDenied {
		t.Errorf("read-only token, write method = %v", got)
	}
	if got := code(static, "DrainNode"); got != codes.Unimplemented {
		t.Errorf("static admin token = %v", got)
	}
	if got := code("orct_"+"0000000000000000."+adminSecret[len(adminSecret)-64:], "ListNodes"); got != codes.Unauthenticated {
		t.Errorf("unknown token id = %v", got)
	}

	// Revocation applies to the very next call.
	if err := peer.RemoveAPIToken(admin.ID); err != nil {
		t.Fatal(err)
	}
	if got := code(adminSecret, "ListNodes"); got != codes.Unauthenticated {
		t.Errorf("revoked token = %v", got)
	}
	if got := code(readerSecret, "ListNodes"); got != codes.Unimplemented {
		t.Errorf("revoking one token affected another: %v", got)
	}
}
