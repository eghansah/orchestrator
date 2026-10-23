package raft

import (
	"encoding/json"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestUpdateNodeMeshPreservesUnrelatedFields(t *testing.T) {
	p := startInmemPeer(t)
	n := types.Node{ID: "n2", Address: "n2:7946", DataIP: "10.0.0.2", MeshPubKey: "old", MeshEndpoint: "10.0.0.2:51820",
		Resources: types.NodeResources{CPUCores: 4}}
	if err := p.RegisterNode(n); err != nil {
		t.Fatal(err)
	}
	registered := p.State().Nodes["n2"]
	registered.Status = types.NodeDraining
	if err := p.RegisterNode(registered); err != nil {
		t.Fatal(err)
	}
	before := p.AppliedIndex()
	if changed, err := p.UpdateNodeMesh("n2", "old", "10.0.0.2:51820"); err != nil || changed {
		t.Fatalf("unchanged facts: changed=%v err=%v", changed, err)
	}
	if p.AppliedIndex() != before {
		t.Fatal("unchanged facts wrote to Raft")
	}
	if changed, err := p.UpdateNodeMesh("n2", "new", "198.51.100.2:51900"); err != nil || !changed {
		t.Fatalf("update: changed=%v err=%v", changed, err)
	}
	got := p.State().Nodes["n2"]
	want := registered
	want.MeshPubKey, want.MeshEndpoint = "new", "198.51.100.2:51900"
	if got.MeshSubnet == "" || got.MeshSubnet != want.MeshSubnet || got.MeshAddr != want.MeshAddr ||
		got.Status != types.NodeDraining || got.Address != want.Address || got.DataIP != want.DataIP ||
		got.Resources != want.Resources || got.MeshPubKey != "new" || got.MeshEndpoint != want.MeshEndpoint {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if _, err := p.UpdateNodeMesh("ghost", "k", "h:5000"); err == nil {
		t.Fatal("update for an unregistered node accepted")
	}
}

// A pre-upgrade follower decodes the payload as a plain Node; it must see
// the leader's full current copy, not a node with blank fields.
func TestNodeMeshUpdatePayloadDecodesAsFullNode(t *testing.T) {
	n := types.Node{ID: "n2", Address: "n2:7946", Status: types.NodeDraining, MeshSubnet: "100.64.1.0/24", MeshPubKey: "new"}
	data, err := json.Marshal(nodeRegistration{Node: n, MeshUpdateOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var old types.Node
	if err := json.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	if old.ID != n.ID || old.Status != n.Status || old.MeshSubnet != n.MeshSubnet || old.MeshPubKey != "new" || old.Address != n.Address {
		t.Fatalf("old decoder saw %+v", old)
	}
}
