package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	grpcpeer "google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/agent"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/observed"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func certContext(cert string) context.Context {
	return grpcpeer.NewContext(context.Background(), &grpcpeer.Peer{AuthInfo: credentials.TLSInfo{
		State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Raw: []byte(cert)}}},
	}})
}

func TestReportStateRecordsProtocolVersion(t *testing.T) {
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	if err := peer.RegisterNode(types.Node{ID: "n2", TLSCert: []byte("n2-cert")}); err != nil {
		t.Fatal(err)
	}
	ns := &nodeServer{Agent: agent.New(nil, agent.Config{}), peer: peer, observed: observed.NewStore()}

	report := func(cert string, version uint32) uint32 {
		t.Helper()
		ctx := certContext(cert)
		req := &gen.ReportStateRequest{State: &gen.ActualWorkloadState{NodeId: "n2"}, ProtocolVersion: version}
		if _, err := ns.ReportState(ctx, req); err != nil {
			t.Fatal(err)
		}
		return peer.State().Nodes["n2"].ProtocolVersion
	}

	if got := report("n2-cert", 1); got != 1 {
		t.Fatalf("after report: %d", got)
	}
	forged := &gen.ReportStateRequest{State: &gen.ActualWorkloadState{NodeId: "n2"}, ProtocolVersion: 9}
	if _, err := ns.ReportState(certContext("another-cert"), forged); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("report under another node's name: %v", err)
	}
	if got := peer.State().Nodes["n2"].ProtocolVersion; got != 1 {
		t.Fatalf("another node's certificate changed it to %d", got)
	}
	if got := report("n2-cert", 0); got != 0 { // downgraded to an older build
		t.Fatalf("after downgrade: %d", got)
	}
}
