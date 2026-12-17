package raft

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/pkg/types"
)

func applyRaw(f *fsm, t cmdType) any {
	data, _ := json.Marshal(command{Type: t, Data: json.RawMessage("null")})
	return f.Apply(&raft.Log{Data: data})
}

// Every declared command must have a case in Apply, or replaying it would
// stop the node.
func TestEveryCommandTypeIsHandled(t *testing.T) {
	for c := cmdType(0); c < cmdTypeCount; c++ {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("command %d: %v", c, r)
				}
			}()
			applyRaw(newFSM(), c)
		}()
	}
}

func TestUnknownCommandStopsTheNode(t *testing.T) {
	defer func() {
		r := recover()
		if msg, _ := r.(string); !strings.Contains(msg, "upgrade it") {
			t.Fatalf("recovered %v", r)
		}
	}()
	applyRaw(newFSM(), cmdTypeCount)
}

func TestUpdateNodeProtocol(t *testing.T) {
	p := startInmemPeer(t)
	n := types.Node{ID: "n2", Address: "n2:7946", Status: types.NodeDraining, DataIP: "10.0.0.2"}
	if err := p.RegisterNode(n); err != nil {
		t.Fatal(err)
	}
	want := p.State().Nodes["n2"]
	for _, version := range []uint32{1, 0, 2} { // includes a downgrade
		if changed, err := p.UpdateNodeProtocol("n2", version); err != nil || !changed {
			t.Fatalf("version %d: changed=%v err=%v", version, changed, err)
		}
		got := p.State().Nodes["n2"]
		if got.ProtocolVersion != version || got.Status != want.Status || got.DataIP != want.DataIP || got.MeshSubnet != want.MeshSubnet {
			t.Fatalf("version %d: got %+v", version, got)
		}
	}
	before := p.AppliedIndex()
	if changed, err := p.UpdateNodeProtocol("n2", 2); err != nil || changed || p.AppliedIndex() != before {
		t.Fatalf("unchanged version: changed=%v err=%v", changed, err)
	}
	if _, err := p.UpdateNodeProtocol("ghost", 1); err == nil {
		t.Fatal("update for an unregistered node accepted")
	}
}

func TestProtocolVersionSurvivesSnapshot(t *testing.T) {
	src := newFSM()
	src.state.Nodes["n1"] = types.Node{ID: "n1", ProtocolVersion: 3}
	snap, err := src.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	dst := newFSM()
	if err := dst.Restore(io.NopCloser(bytes.NewReader(snap.(*fsmSnapshot).data))); err != nil {
		t.Fatal(err)
	}
	if got := dst.State().Nodes["n1"].ProtocolVersion; got != 3 {
		t.Fatalf("got %d", got)
	}
}

func TestRequireProtocol(t *testing.T) {
	p := startInmemPeer(t)
	// The leader runs this build, so its own record is not needed.
	if err := p.RequireProtocol(1); err != nil {
		t.Fatalf("leader alone: %v", err)
	}
	for _, n := range []types.Node{{ID: "n1"}, {ID: "old"}} {
		if err := p.RegisterNode(n); err != nil {
			t.Fatal(err)
		}
	}
	err := p.RequireProtocol(1)
	if err == nil || !strings.Contains(err.Error(), "old") || strings.Contains(err.Error(), "n1") {
		t.Fatalf("one old node: %v", err)
	}
	if _, err := p.UpdateNodeProtocol("old", 1); err != nil {
		t.Fatal(err)
	}
	if err := p.RequireProtocol(1); err != nil {
		t.Fatalf("all upgraded: %v", err)
	}
}

func TestEveryCommandDeclaresAProtocol(t *testing.T) {
	for c := cmdType(0); c < cmdTypeCount; c++ {
		if _, ok := commandProtocol[c]; !ok {
			t.Errorf("command %d has no entry in commandProtocol", c)
		}
	}
}

func TestLeaderRefusesNewCommandsWhileANodeIsOlder(t *testing.T) {
	p := startInmemPeer(t)
	if err := p.RegisterNode(types.Node{ID: "old"}); err != nil {
		t.Fatal(err)
	}
	before := p.AppliedIndex()
	refused := map[string]error{
		"new command":      p.RecordSecrets("web", "", nil),
		"workload secrets": p.ApplyWorkload(types.Workload{ID: "w", Container: &types.ContainerSpec{Secrets: []types.ServiceSecret{{Name: "A"}}}}),
		"managed domain":   p.ApplyDomain(types.Domain{ID: "d", PKIMount: "pki"}),
	}
	for name, err := range refused {
		if !IsRejected(err) || !strings.Contains(err.Error(), "old") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if p.AppliedIndex() != before {
		t.Fatal("a refused command was written")
	}
	if err := p.ApplyWorkload(types.Workload{ID: "plain", Container: &types.ContainerSpec{}}); err != nil {
		t.Fatalf("existing feature refused: %v", err)
	}
}

func TestRemoveNodes(t *testing.T) {
	p := startInmemPeer(t)
	// Two old nodes must be removable together, or each would block the other.
	for _, id := range []string{"old1", "old2"} {
		if err := p.RegisterNode(types.Node{ID: id, TLSCert: []byte(id + "-cert")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.raft.AddNonvoter("old1", "old1:7947", 0, applyTimeout).Error(); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveNodes([]string{"old1"}, time.Now()); !IsRejected(err) {
		t.Fatalf("removal while another node is older: %v", err)
	}
	if !p.IsMember("old1") {
		t.Fatal("a refused removal changed membership")
	}
	if err := p.RemoveNodes([]string{"n1"}, time.Now()); !IsRejected(err) {
		t.Fatalf("removing the leader: %v", err)
	}
	if err := p.RemoveNodes([]string{"old1", "old2"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if p.IsMember("old1") || p.IsMember("old2") {
		t.Fatal("still a member")
	}
	if !p.IsRevoked([]byte("old1-cert")) || p.IsRevoked([]byte("other")) {
		t.Fatal("wrong revocations")
	}
	if err := p.RegisterNode(types.Node{ID: "again", TLSCert: []byte("old1-cert")}); !IsRejected(err) {
		t.Fatalf("revoked certificate registered again: %v", err)
	}
}
