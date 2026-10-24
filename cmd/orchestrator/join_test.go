package main

import (
	"bytes"
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/tlsutil"
)

// With a join string, a seed whose certificate does not match the pin is
// refused before the join token is sent; the right pin admits the node and
// returns the leader certificate to pin next.
func TestJoinStringVerifiesSeedBeforeSendingToken(t *testing.T) {
	f := startAuthFixture(t, testJoinToken)
	newcomer := newCert(t, "node-b")
	der := tlsutil.CertDER(newcomer)

	wrong := heartbeatTarget{addr: f.addr, pin: tlsutil.CertPin(tlsutil.CertDER(f.stranger))}
	if _, _, ok := doHeartbeat(testCtx(t), wrong, newcomer, der, "node-b", "b:7946", "", "", testJoinToken, "", ""); ok {
		t.Fatal("heartbeat succeeded against a seed that does not match the pin")
	}
	if _, known := f.peer.State().Nodes["node-b"]; known {
		t.Fatal("the seed admitted the node, so the token reached an unverified server")
	}

	right := heartbeatTarget{addr: f.addr, pin: tlsutil.CertPin(tlsutil.CertDER(f.serverCert))}
	next, _, ok := doHeartbeat(testCtx(t), right, newcomer, der, "node-b", "b:7946", "", "", testJoinToken, "", "")
	if !ok {
		t.Fatal("heartbeat with the right pin failed")
	}
	if !bytes.Equal(next.cert, tlsutil.CertDER(f.serverCert)) || next.addr != f.addr {
		t.Fatalf("next target = %s with cert match %v", next.addr, bytes.Equal(next.cert, tlsutil.CertDER(f.serverCert)))
	}
	if _, known := f.peer.State().Nodes["node-b"]; !known {
		t.Fatal("node not admitted with a verified seed")
	}
}

// redirectingNode is a follower answering every heartbeat with a redirect.
type redirectingNode struct {
	gen.UnimplementedNodeServiceServer
	leaderAddr string
	leaderCert []byte
	ownCert    []byte
}

func (r redirectingNode) Heartbeat(context.Context, *gen.HeartbeatRequest) (*gen.HeartbeatResponse, error) {
	return &gen.HeartbeatResponse{LeaderId: "leader", LeaderAddress: r.leaderAddr, TlsCert: r.ownCert, LeaderTlsCert: r.leaderCert}, nil
}

// A redirect pins the leader's certificate, not the follower's.
func TestHeartbeatRedirectPinsLeaderCert(t *testing.T) {
	followerCert, leaderCert := newCert(t, "follower"), newCert(t, "leader")
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsutil.ServerTLSConfig(followerCert))))
	gen.RegisterNodeServiceServer(srv, redirectingNode{leaderAddr: "leader:7946",
		leaderCert: tlsutil.CertDER(leaderCert), ownCert: tlsutil.CertDER(followerCert)})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	me := newCert(t, "node-b")
	target := heartbeatTarget{addr: lis.Addr().String(), cert: tlsutil.CertDER(followerCert)}
	next, _, ok := doHeartbeat(testCtx(t), target, me, tlsutil.CertDER(me), "node-b", "b:7946", "", "", testJoinToken, "", "")
	if !ok || next.addr != "leader:7946" || !bytes.Equal(next.cert, tlsutil.CertDER(leaderCert)) {
		t.Fatalf("next = %s, leader cert pinned = %v", next.addr, bytes.Equal(next.cert, tlsutil.CertDER(leaderCert)))
	}
}
