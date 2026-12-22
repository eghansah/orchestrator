package main

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/internal/observed"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestReportStateReachesLeaderAndFollowers(t *testing.T) {
	cert := newCert(t, "reporter")
	pinned := tlsutil.CertDER(cert)
	nodes := map[string]types.Node{"reporter": {Address: "unused:1234"}}
	stores := map[string]*observed.Store{}
	for _, id := range []string{"leader", "follower"} {
		serverCert := newCert(t, id)
		peer, err := internraft.NewInmemPeer(id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = peer.Shutdown() })
		if err := peer.RegisterNode(types.Node{ID: "reporter", TLSCert: pinned}); err != nil {
			t.Fatal(err)
		}
		ns := &nodeServer{Agent: agent.New(nil, agent.Config{NodeID: id}), peer: peer, observed: observed.NewStore()}
		srv := newGRPCServer(serverCert, func(der []byte) bool { return bytes.Equal(der, pinned) }, testAdminToken, ns, gen.UnimplementedControlServiceServer{})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(srv.Stop)
		nodes[id] = types.Node{Address: ln.Addr().String(), TLSCert: tlsutil.CertDER(serverCert)}
		stores[id] = ns.observed
	}
	snapshot := types.ActualWorkloadState{NodeID: "reporter", ReportedAt: time.Now(), Containers: []types.ActualContainer{{WorkloadID: "web", MeshIP: "100.64.1.2"}}}
	reportStateToNodes(context.Background(), cert, "reporter", "", nodes, snapshot)
	for id, store := range stores {
		got := store.AllStates()["reporter"]
		if len(got.Containers) != 1 || got.Containers[0].MeshIP != "100.64.1.2" {
			t.Errorf("%s did not receive remote mesh state: %+v", id, got)
		}
	}
}

func TestMeshEntriesHashIncludesNameIPAssociation(t *testing.T) {
	a := []meshidx.MeshEntry{{Name: "web", MeshIPs: []string{"100.64.1.2"}}, {Name: "api", MeshIPs: []string{"100.64.1.3"}}}
	b := []meshidx.MeshEntry{{Name: "web", MeshIPs: []string{"100.64.1.3"}}, {Name: "api", MeshIPs: []string{"100.64.1.2"}}}
	if meshEntriesHash(a) == meshEntriesHash(b) {
		t.Fatal("swapping workloads' IPs did not change config hash")
	}
}

func TestMeshEntriesHashIncludesEmptyAliases(t *testing.T) {
	if meshEntriesHash(nil) == meshEntriesHash([]meshidx.MeshEntry{{Name: "payments-pinned"}}) {
		t.Fatal("adding an alias without endpoints did not change config hash")
	}
}
