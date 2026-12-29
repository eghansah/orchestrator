package main

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/tlsutil"
)

// tokenRecorder serves ControlService over the node's TLS identity and
// records every authorization header it receives.
type tokenRecorder struct {
	mu     sync.Mutex
	tokens []string
}

func (r *tokenRecorder) intercept(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	r.mu.Lock()
	r.tokens = append(r.tokens, md.Get("authorization")...)
	r.mu.Unlock()
	return handler(ctx, req)
}

func (r *tokenRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.tokens...)
}

func startServer(t *testing.T) (addr, certDir string, rec *tokenRecorder) {
	t.Helper()
	certDir = t.TempDir()
	cert, err := tlsutil.LoadOrCreate(certDir, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	rec = &tokenRecorder{}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))), grpc.UnaryInterceptor(rec.intercept))
	gen.RegisterControlServiceServer(srv, gen.UnimplementedControlServiceServer{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), certDir, rec
}

// call makes one RPC carrying the admin token, as dial would.
func call(t *testing.T, server string) error {
	t.Helper()
	tlsCfg, err := serverTLSConfig(server)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(server, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithPerRPCCredentials(tokenCreds{"admin-secret"}))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = gen.NewControlServiceClient(conn).ListWorkloads(t.Context(), &gen.ListWorkloadsRequest{})
	return err
}

func resetTrustFlags(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // no saved pins
	serverPin, insecureSkipVerify, dataDir = "", false, t.TempDir()
	t.Cleanup(func() { serverPin, insecureSkipVerify, dataDir = "", false, "" })
}

func TestCtlVerifiesServerBeforeSendingToken(t *testing.T) {
	addr, certDir, rec := startServer(t)
	resetTrustFlags(t)

	// Wrong pin: refused in the handshake, token never sent.
	serverPin = tlsutil.CertPin([]byte("some other certificate"))
	if err := call(t, addr); err == nil || strings.Contains(err.Error(), "Unimplemented") {
		t.Fatalf("wrong pin: %v", err)
	}
	if got := rec.seen(); len(got) != 0 {
		t.Fatalf("token reached an unverified server: %v", got)
	}

	// Right pin: the RPC goes through (Unimplemented) with the token.
	cert, err := tlsutil.LoadOrCreate(certDir, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	serverPin = tlsutil.CertPin(tlsutil.CertDER(cert))
	if err := call(t, addr); err == nil || !strings.Contains(err.Error(), "Unimplemented") {
		t.Fatalf("right pin: %v", err)
	}
	if got := rec.seen(); len(got) != 1 || got[0] != "Bearer admin-secret" {
		t.Fatalf("tokens seen = %v", got)
	}

	// Localhost: pinned automatically from the local node's certificate.
	serverPin, dataDir = "", certDir
	if err := call(t, addr); err == nil || !strings.Contains(err.Error(), "Unimplemented") {
		t.Fatalf("localhost auto-pin: %v", err)
	}
}

func TestCtlRefusesUnpinnedRemoteServer(t *testing.T) {
	resetTrustFlags(t)
	if _, err := serverTLSConfig("node-b.example:7946"); err == nil || !strings.Contains(err.Error(), "ctl --server node-b.example:7946 login") {
		t.Fatalf("unpinned remote server: %v", err)
	}
	if err := saveCtlConfig(ctlConfig{Pins: map[string]string{"node-b.example:7946": tlsutil.CertPin([]byte("x"))}}); err != nil {
		t.Fatal(err)
	}
	if _, err := serverTLSConfig("node-b.example:7946"); err != nil {
		t.Fatalf("saved pin not used: %v", err)
	}
	insecureSkipVerify = true
	if _, err := serverTLSConfig("node-c.example:7946"); err != nil {
		t.Fatalf("explicit opt-out: %v", err)
	}
}
