package control

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

// countingNode counts ExecuteCronFiring calls and reports success.
type countingNode struct {
	gen.UnimplementedNodeServiceServer
	calls atomic.Int32
}

func (n *countingNode) ExecuteCronFiring(context.Context, *gen.ExecuteCronFiringRequest) (*gen.ExecuteCronFiringResponse, error) {
	n.calls.Add(1)
	return &gen.ExecuteCronFiringResponse{Accepted: true}, nil
}

func TestRejectedCronClaimNeverExecutes(t *testing.T) {
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatalf("start raft: %v", err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })

	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "worker")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	node := &countingNode{}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(cert))))
	gen.RegisterNodeServiceServer(srv, node)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	if err := peer.RegisterNode(types.Node{ID: "worker", Address: lis.Addr().String(), Status: types.NodeHealthy, TLSCert: tlsutil.CertDER(cert), ProtocolVersion: types.ProtocolVersion}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	ctrl := New(peer, "leader", "", cert, nil, t.TempDir(), "")
	cs := NewCronScheduler(ctrl)
	job := types.CronJobSpec{ID: "j1", Name: "job", Image: "busybox", Timeout: time.Second}
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

	if err := peer.ClaimCronFiring(types.CronFiring{ID: "existing", JobID: job.ID, ScheduledAt: at, Status: types.FiringClaimed}); err != nil {
		t.Fatalf("pre-claim: %v", err)
	}
	if _, err := cs.claimAndExecute(context.Background(), job, at); !internraft.IsRejected(err) {
		t.Fatalf("claimAndExecute on claimed slot: err = %v, want rejection", err)
	}

	// Positive control: an unclaimed slot does execute, proving the counter works.
	if _, err := cs.claimAndExecute(context.Background(), job, at.Add(time.Minute)); err != nil {
		t.Fatalf("claimAndExecute on free slot: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for node.calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // give a stray execution for the rejected claim time to show up
	if got := node.calls.Load(); got != 1 {
		t.Fatalf("ExecuteCronFiring calls = %d, want exactly 1 (the free slot)", got)
	}
}

func TestCreateSecretRejectsExistingNameBeforeOpenBao(t *testing.T) {
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatalf("start raft: %v", err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	if err := peer.ApplySecret(types.Secret{ID: "s1", Name: "db-pass", BaoPath: types.SecretPathPrefix + "db-pass"}); err != nil {
		t.Fatalf("seed secret: %v", err)
	}
	ctrl := New(peer, "leader", "", tls.Certificate{}, nil, t.TempDir(), "")

	// OpenBao is not configured: reaching the write step would fail with
	// FailedPrecondition, so AlreadyExists proves no OpenBao write was attempted.
	_, err = ctrl.CreateSecret(context.Background(), &gen.CreateSecretRequest{Name: "db-pass", Value: "x"})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("CreateSecret duplicate: code = %v (%v), want AlreadyExists", status.Code(err), err)
	}
}
