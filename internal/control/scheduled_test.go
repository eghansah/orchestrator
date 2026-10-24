package control

import (
	"context"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// strand commits a workload as a leader that died right after assigning it.
func strand(c *cluster, id, node string, scheduledAgo time.Duration) {
	c.t.Helper()
	wl := types.Workload{ID: id, Kind: types.KindContainer, Phase: types.PhaseScheduled, NodeID: node,
		ScheduledAt: time.Now().Add(-scheduledAgo),
		Container:   &types.ContainerSpec{Name: id, Image: "nginx"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		c.t.Fatal(err)
	}
}

// Leader died before the runtime was created: re-placed on the same node.
func TestStrandedScheduledIsPlacedOnItsNode(t *testing.T) {
	c := newCluster(t)
	n0 := c.addNode("n0")
	n1 := c.addNode("n1")
	strand(c, "w1", "n1", time.Minute)

	c.rec.reconcile(context.Background())
	got := c.peer.State().Workloads["w1"]
	if got.Phase != types.PhaseRunning || got.NodeID != "n1" {
		t.Fatalf("phase %v node %q, want running on n1", got.Phase, got.NodeID)
	}
	if len(n1.placements()) != 1 || len(n0.placements()) != 0 {
		t.Fatalf("placements n0=%v n1=%v", n0.placements(), n1.placements())
	}
}

// Leader died after the runtime was created: the report settles it without
// another placement.
func TestStrandedScheduledFoundRunning(t *testing.T) {
	c := newCluster(t)
	n0 := c.addNode("n0")
	actual := fixedActual{"n0": {NodeID: "n0", ReportedAt: time.Now(),
		Containers: []types.ActualContainer{{WorkloadID: "w1", Name: "w1", State: types.StateRunning}}}}
	c.rec = NewReconciler(c.ctrl, actual)
	strand(c, "w1", "n0", time.Minute)

	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["w1"]; got.Phase != types.PhaseRunning || got.PlacedAt.IsZero() {
		t.Fatalf("phase %v placedAt %v, want running with a placement time", got.Phase, got.PlacedAt)
	}
	if len(n0.placements()) != 0 {
		t.Fatal("re-placed a workload already running on its node")
	}
}

// Recently scheduled, or still being placed by this leader: left alone.
func TestScheduledInProgressIsLeftAlone(t *testing.T) {
	c := newCluster(t)
	n0 := c.addNode("n0")
	strand(c, "fresh", "n0", 0)
	strand(c, "slow", "n0", time.Minute)
	c.ctrl.placing = map[string]bool{"slow": true}

	c.rec.reconcile(context.Background())
	for _, id := range []string{"fresh", "slow"} {
		if got := c.peer.State().Workloads[id].Phase; got != types.PhaseScheduled {
			t.Errorf("%s phase = %v, want scheduled", id, got)
		}
	}
	if len(n0.placements()) != 0 {
		t.Fatalf("placements = %v", n0.placements())
	}
}

// Its node is unreachable: it may be running there, so it is not moved.
func TestStrandedScheduledOnUnhealthyNodeStays(t *testing.T) {
	c := newCluster(t)
	other := c.addNode("n0")
	c.setNode(types.Node{ID: "down", Address: "127.0.0.1:1", Status: types.NodeUnreachable})
	strand(c, "w1", "down", time.Minute)

	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["w1"]; got.Phase != types.PhaseScheduled || got.NodeID != "down" {
		t.Fatalf("phase %v node %q, want scheduled on down", got.Phase, got.NodeID)
	}
	if len(other.placements()) != 0 {
		t.Fatal("moved an ambiguous workload to another node")
	}
}
