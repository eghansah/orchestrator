package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/tlsutil"
)

func TestReadOnlyTokenCanOnlyRead(t *testing.T) {
	const admin, reader = "admin-token-admin-token-admin-token", "reader-token-reader-token-reader-tok"
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	// Unimplemented handlers: a call that gets past auth answers Unimplemented.
	srv := newGRPCServer(cert, func([]byte) bool { return false }, admin,
		gen.UnimplementedNodeServiceServer{}, gen.UnimplementedControlServiceServer{}, reader)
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
	allowed := map[string]bool{
		"ListWorkloads": true, "ListNodes": true, "GetClusterState": true, "ListIngress": true,
		"ListService": true, "ListSecrets": true, "ListDeletedItems": true, "ListConfigValues": true,
		"ListCronJobs": true, "ListCronFirings": true, "GetBaoSealStatus": true,
		"ListApps": true, "ListReleases": true, "GetRelease": true, "ListRegistries": true,
		"GetMTLS":         true, // policy and certificate expiry, never keys
		"InspectWorkload": true, // GetWorkloadLogs is not: container output is whatever the app printed
	}
	// Every method in the service, so a new one is checked too.
	for _, m := range gen.ControlService_ServiceDesc.Methods {
		want := codes.PermissionDenied
		if allowed[m.MethodName] {
			want = codes.Unimplemented
		}
		if got := code(reader, m.MethodName); got != want {
			t.Errorf("read-only %s = %v, want %v", m.MethodName, got, want)
		}
		if got := code(admin, m.MethodName); got != codes.Unimplemented {
			t.Errorf("admin %s = %v", m.MethodName, got)
		}
	}
	if got := code("wrong", "ListNodes"); got != codes.Unauthenticated {
		t.Errorf("wrong token = %v", got)
	}
}

func TestLoadReadOnlyToken(t *testing.T) {
	admin := strings.Repeat("a", 32)
	for content, want := range map[string]string{
		"": "", "short": "", admin: "", strings.Repeat("r", 32) + "\n": strings.Repeat("r", 32),
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "readonly-token"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := loadReadOnlyToken(dir, admin); got != want {
			t.Errorf("content %q = %q, want %q", content, got, want)
		}
	}
	if got := loadReadOnlyToken(t.TempDir(), admin); got != "" {
		t.Errorf("no file = %q", got)
	}
}
