package raft

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/pkg/types"
)

func register(t *testing.T, f *fsm, id string) {
	t.Helper()
	apply(t, f, cmdRegisterNode, types.Node{ID: id, Address: id + ":7946", Status: types.NodeHealthy})
}

// A cluster that never stored a range, and one created before the range was
// settable, both mean the range they always used. Replaying an old log must
// hand out the subnets it did.
func TestMeshRangeDefaultsToTheLegacyRangeWhenNeverSet(t *testing.T) {
	f := newFSM()
	if got := f.State().MeshCIDR; got != meshcidr.Legacy {
		t.Fatalf("a fresh state starts at %q, want the legacy %q", got, meshcidr.Legacy)
	}
	register(t, f, "a")
	register(t, f, "b")
	st := f.State()
	if st.Nodes["a"].MeshSubnet != "100.64.0.0/24" || st.Nodes["b"].MeshSubnet != "100.64.1.0/24" {
		t.Fatalf("replay allocated %s and %s", st.Nodes["a"].MeshSubnet, st.Nodes["b"].MeshSubnet)
	}
	// An older snapshot without the field restores to "", which still means legacy.
	g := newFSM()
	g.state.MeshCIDR = ""
	register(t, g, "a")
	if got := g.State().Nodes["a"].MeshSubnet; got != "100.64.0.0/24" {
		t.Fatalf("empty range allocated %s", got)
	}
}

func TestSetMeshCIDRBeforeAnyNodeJustChangesTheRange(t *testing.T) {
	f := newFSM()
	apply(t, f, cmdSetMeshCIDR, meshcidr.Default)
	register(t, f, "a")
	st := f.State()
	if st.MeshCIDR != meshcidr.Default || st.Nodes["a"].MeshSubnet != "172.29.0.0/24" || st.Nodes["a"].MeshAddr != "172.29.0.1" {
		t.Fatalf("range %q, node %s via %s", st.MeshCIDR, st.Nodes["a"].MeshSubnet, st.Nodes["a"].MeshAddr)
	}
	register(t, f, "b")
	if got := f.State().Nodes["b"].MeshSubnet; got != "172.29.1.0/24" {
		t.Fatalf("second node got %s", got)
	}
	// Re-registering keeps the subnet.
	register(t, f, "a")
	if got := f.State().Nodes["a"].MeshSubnet; got != "172.29.0.0/24" {
		t.Fatalf("re-registration moved the node to %s", got)
	}
}

func TestSetMeshCIDRMovesEveryExistingNode(t *testing.T) {
	f := newFSM()
	for _, id := range []string{"node-c", "node-a", "node-b"} {
		register(t, f, id)
	}
	// A node that never enabled the mesh has no subnet and must stay that way.
	f.state.Nodes["plain"] = types.Node{ID: "plain", Address: "plain:7946"}
	before := f.State()
	apply(t, f, cmdSetMeshCIDR, "172.29.0.0/16")
	st := f.State()

	if st.MeshCIDR != "172.29.0.0/16" {
		t.Fatalf("range %q", st.MeshCIDR)
	}
	// ID order, so every replica agrees whatever order the nodes registered in.
	for id, want := range map[string]string{"node-a": "172.29.0.0/24", "node-b": "172.29.1.0/24", "node-c": "172.29.2.0/24"} {
		n := st.Nodes[id]
		if n.MeshSubnet != want {
			t.Errorf("%s moved to %s, want %s", id, n.MeshSubnet, want)
		}
		if n.MeshAddr == "" || n.MeshAddr == before.Nodes[id].MeshAddr {
			t.Errorf("%s's address was not moved: %q", id, n.MeshAddr)
		}
		if n.Address != id+":7946" {
			t.Errorf("%s lost an unrelated field: %+v", id, n)
		}
	}
	if st.Nodes["node-a"].MeshAddr != "172.29.0.1" {
		t.Errorf("address is not the first host: %s", st.Nodes["node-a"].MeshAddr)
	}
	if p := st.Nodes["plain"]; p.MeshSubnet != "" || p.MeshAddr != "" {
		t.Errorf("a node without the mesh got %+v", p)
	}
}

func TestSetMeshCIDRThatCannotHoldTheNodesChangesNothing(t *testing.T) {
	f := newFSM()
	register(t, f, "a")
	register(t, f, "b")
	before := f.State()
	// A /24 holds one node's /24, not two.
	data := mustCommand(t, cmdSetMeshCIDR, "172.29.0.0/24")
	if err, ok := f.Apply(rawLog(data)).(error); !ok || err == nil {
		t.Fatal("expected the too-small range to be rejected")
	}
	after := f.State()
	if after.MeshCIDR != before.MeshCIDR || after.Nodes["a"].MeshSubnet != before.Nodes["a"].MeshSubnet || after.Nodes["b"].MeshSubnet != before.Nodes["b"].MeshSubnet {
		t.Fatalf("a rejected range changed the state: %+v -> %+v", before.Nodes, after.Nodes)
	}
	// The same for text that is not a range at all.
	if err, ok := f.Apply(rawLog(mustCommand(t, cmdSetMeshCIDR, "not a range"))).(error); !ok || err == nil {
		t.Fatal("expected garbage to be rejected")
	}
}

func TestSetMeshCIDRToTheSameRangeIsANoOp(t *testing.T) {
	f := newFSM()
	register(t, f, "a")
	apply(t, f, cmdSetMeshCIDR, meshcidr.Legacy)
	if got := f.State().Nodes["a"].MeshSubnet; got != "100.64.0.0/24" {
		t.Fatalf("an unchanged range moved the node to %s", got)
	}
	// An unmasked spelling is the same range.
	apply(t, f, cmdSetMeshCIDR, "172.29.5.7/16")
	if got := f.State().MeshCIDR; got != "172.29.0.0/16" {
		t.Fatalf("range %q was not canonicalised", got)
	}
}

func TestPeerSetMeshCIDRRefusesUnsuitableRangesBeforeWriting(t *testing.T) {
	p := &Peer{} // validation happens before anything touches Raft
	for _, bad := range []string{"", "nonsense", "0.0.0.0/0", "172.29.0.0/25", "127.0.0.0/16", "172.29.1.1/16"} {
		_, err := p.SetMeshCIDR(bad)
		if err == nil || !IsRejected(err) {
			t.Errorf("%q: error %v, want a rejection", bad, err)
		}
		var r *RejectedError
		if !errors.As(err, &r) {
			t.Errorf("%q: not a *RejectedError", bad)
		}
	}
}

func mustCommand(t *testing.T, typ cmdType, payload any) []byte {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := json.Marshal(command{Type: typ, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

func rawLog(data []byte) *raft.Log { return &raft.Log{Data: data} }
