package webui

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/eghansah/orchestrator/internal/control"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

// stubNodeAgent stands in for a real agent's NodeService: it accepts any
// PlaceWorkload call so tests can exercise real Raft/control-plane placement
// without nerdctl or OpenBao.
type stubNodeAgent struct {
	gen.UnimplementedNodeServiceServer
}

func (stubNodeAgent) PlaceWorkload(ctx context.Context, req *gen.PlaceWorkloadRequest) (*gen.PlaceWorkloadResponse, error) {
	return &gen.PlaceWorkloadResponse{Accepted: true}, nil
}

// freeAddr reserves an ephemeral local port and immediately releases it so
// the caller can hand the address to a component (like Raft) that binds it
// later.
func freeAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	addr := lis.Addr().String()
	lis.Close()
	return addr
}

// newTestServer builds a *Server backed by a real single-voter Raft peer and
// a real control.Server, with a stub NodeService standing in for the agent so
// SubmitContainer/SubmitStack exercise the genuine scheduleAndPlace path
// (pickNode -> ApplyWorkload -> resolveConfigRefs/resolveSecrets -> placeOnNode)
// instead of a mock.
func newTestServer(t *testing.T) *Server {
	t.Helper()

	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "n1")
	if err != nil {
		t.Fatalf("load/create TLS cert: %v", err)
	}
	peer, err := internraft.NewPeer(internraft.Config{
		NodeID:    "n1",
		BindAddr:  freeAddr(t),
		DataDir:   t.TempDir(),
		Bootstrap: true,
		TLSCert:   &cert,
	})
	if err != nil {
		t.Fatalf("new peer: %v", err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })

	deadline := time.Now().Add(5 * time.Second)
	for !peer.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("peer never became leader")
		}
		time.Sleep(20 * time.Millisecond)
	}

	certDER := tlsutil.CertDER(cert)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for node service: %v", err)
	}
	isPinned := func(d []byte) bool { return string(d) == string(certDER) }
	grpcSrv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))),
		grpc.UnaryInterceptor(tlsutil.NodeAuthInterceptor(isPinned)),
	)
	gen.RegisterNodeServiceServer(grpcSrv, stubNodeAgent{})
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	if err := peer.RegisterNode(types.Node{
		ID:      "n1",
		Address: lis.Addr().String(),
		Status:  types.NodeHealthy,
		TLSCert: certDER,
	}); err != nil {
		t.Fatalf("register node: %v", err)
	}

	ctrl := control.New(peer, "n1", lis.Addr().String(), cert, nil, t.TempDir(), "")
	return &Server{peer: peer, ctrl: ctrl}
}

// TestApplyBundle_ConfigValuesImportBeforeWorkloads proves the ordering fix:
// a container whose ConfigRefs point at a config value carried in the same
// bundle must place successfully, which requires the config value to already
// be in Raft state by the time the workload is submitted.
func TestApplyBundle_ConfigValuesImportBeforeWorkloads(t *testing.T) {
	s := newTestServer(t)

	bundle := &export.Bundle{
		ConfigValues: []export.ConfigEntry{
			{Name: "greeting", Value: "hello"},
		},
		Workloads: []export.WorkloadEntry{
			{
				Kind: "container",
				Container: &types.ContainerSpec{
					Name:       "web",
					Image:      "example/web:latest",
					ConfigRefs: map[string]string{"GREETING": "greeting"},
				},
			},
		},
	}

	report := s.applyBundle(context.Background(), bundle, false)

	if len(report.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", report.Errors)
	}
	if report.Imported["config_values"] != 1 {
		t.Errorf("config_values imported = %d, want 1", report.Imported["config_values"])
	}
	if report.Imported["workloads"] != 1 {
		t.Errorf("workloads imported = %d, want 1 (config ref should have resolved before placement)", report.Imported["workloads"])
	}
}

// TestApplyBundle_UnresolvableConfigRefIsReportedAsError covers the second
// fix: a workload that fails placement (here, because its config ref names
// something absent from the bundle entirely) must show up in report.Errors
// instead of being silently counted as imported.
func TestApplyBundle_UnresolvableConfigRefIsReportedAsError(t *testing.T) {
	s := newTestServer(t)

	bundle := &export.Bundle{
		Workloads: []export.WorkloadEntry{
			{
				Kind: "container",
				Container: &types.ContainerSpec{
					Name:       "web",
					Image:      "example/web:latest",
					ConfigRefs: map[string]string{"GREETING": "does-not-exist"},
				},
			},
		},
	}

	report := s.applyBundle(context.Background(), bundle, false)

	if report.Imported["workloads"] != 0 {
		t.Errorf("workloads imported = %d, want 0 for a workload that failed placement", report.Imported["workloads"])
	}
	if len(report.Errors) != 1 {
		t.Fatalf("errors = %v, want exactly one reporting the failed placement", report.Errors)
	}
}

// A registry exported without its password (it was kept in OpenBao) must be
// reported on import, or its first private pull fails with no hint why.
func TestApplyBundle_RegistryWithoutPasswordIsReported(t *testing.T) {
	s := newTestServer(t)
	bundle := &export.Bundle{Registries: []export.RegistryEntry{
		{Name: "ghcr", URL: "https://ghcr.io", Username: "me"},
		{Name: "withpw", URL: "https://reg.example", Username: "u", Password: "p"},
		{Name: "public", URL: "https://public.example"},
	}}
	report := s.applyBundle(context.Background(), bundle, false)
	if len(report.Errors) != 0 {
		t.Fatalf("errors: %v", report.Errors)
	}
	if report.Imported["registries"] != 3 {
		t.Errorf("registries imported = %d, want 3", report.Imported["registries"])
	}
	if len(report.Notes) != 1 || !strings.Contains(report.Notes[0], "registry ghcr") || !strings.Contains(report.Notes[0], "ctl registry update ghcr --password-stdin") {
		t.Errorf("notes = %v, want one about ghcr only", report.Notes)
	}
}
