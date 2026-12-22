package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// drainCluster has the given workloads running on node a, and b free.
func drainCluster(t *testing.T, workloads ...types.Workload) (c *cluster, a, b *fakeNode) {
	t.Helper()
	c = newCluster(t)
	a, b = c.addNode("a"), c.addNode("b")
	c.upgraded()
	for _, wl := range workloads {
		wl.NodeID, wl.Phase = "a", types.PhaseRunning
		if _, err := c.peer.CreateWorkload(wl); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := c.ctrl.DrainNode(context.Background(), &gen.DrainNodeRequest{NodeId: "a"})
	if err != nil || !resp.Accepted {
		t.Fatal(resp, err)
	}
	return c, a, b
}

// cycle reconciles once against what the workloads say is running.
func (c *cluster) cycle() {
	var all []types.Workload
	for _, wl := range c.peer.State().Workloads {
		all = append(all, wl)
	}
	states := fixedActual{}
	for _, wl := range all {
		if wl.NodeID == "" || wl.Container == nil {
			continue
		}
		node := states[wl.NodeID]
		node.NodeID, node.ReportedAt = wl.NodeID, time.Now()
		node.Containers = append(node.Containers, types.ActualContainer{WorkloadID: wl.ID, Name: wl.Name(), State: types.StateRunning})
		states[wl.NodeID] = node
	}
	c.rec.actual = states
	c.rec.reconcile(context.Background())
}

func plain(id string) types.Workload {
	return types.Workload{ID: id, Kind: types.KindContainer, Container: &types.ContainerSpec{Name: id, Image: "x"}}
}

func TestDrainMovesOneAtATime(t *testing.T) {
	c, a, b := drainCluster(t, plain("one"), plain("two"))
	c.cycle()
	if len(a.removed) != 1 || len(b.placements()) != 1 {
		t.Fatalf("after one cycle: removed %v, placed %v", a.removed, b.placements())
	}
	c.cycle()
	for _, id := range []string{"one", "two"} {
		if wl := c.peer.State().Workloads[id]; wl.NodeID != "b" || wl.Phase != types.PhaseRunning {
			t.Errorf("%s: node %s, phase %v", id, wl.NodeID, wl.Phase)
		}
	}
	if !slices.Equal(a.removeKeep, []bool{true, true}) {
		t.Errorf("anonymous volumes must be kept: %v", a.removeKeep)
	}
}

func TestDrainLeavesWhatCannotMove(t *testing.T) {
	db := plain("db")
	db.Container.Volumes = []types.VolumeMount{{Source: "data", Target: "/data"}}
	c, a, b := drainCluster(t, db)
	c.cycle()
	if len(a.removed)+len(b.placements()) != 0 || !strings.Contains(c.ctrl.drainBlock("db"), "volumes") {
		t.Fatalf("removed %v, placed %v, why %q", a.removed, b.placements(), c.ctrl.drainBlock("db"))
	}

	// With nowhere to go, nothing is stopped.
	c, a, _ = drainCluster(t, plain("web"))
	n := c.peer.State().Nodes["b"]
	n.Status = types.NodeDraining
	c.setNode(n)
	c.cycle()
	if len(a.removed) != 0 || c.ctrl.drainBlock("web") == "" {
		t.Fatalf("removed %v, why %q", a.removed, c.ctrl.drainBlock("web"))
	}

	// Undrained, the note goes and the workload stays.
	if _, err := c.ctrl.UndrainNode(context.Background(), &gen.UndrainNodeRequest{NodeId: "a"}); err != nil {
		t.Fatal(err)
	}
	c.cycle()
	if len(a.removed) != 0 || c.ctrl.drainBlock("web") != "" || c.peer.State().Nodes["a"].Status != types.NodeHealthy {
		t.Fatalf("removed %v, why %q", a.removed, c.ctrl.drainBlock("web"))
	}
}

func TestDrainMovesReplicasOnlyWhileTheOthersRun(t *testing.T) {
	c := newCluster(t)
	a := c.addNode("a")
	c.addNode("b")
	c.upgraded()
	c.submitReplicated("web", "web", 2)
	for range 3 {
		c.cycle()
	}
	spare := c.addNode("c")
	c.upgraded()
	if _, err := c.ctrl.DrainNode(context.Background(), &gen.DrainNodeRequest{NodeId: "a"}); err != nil {
		t.Fatal(err)
	}
	// Nothing is known about the sibling, so the replica on a stays.
	c.rec.actual = fixedActual{"a": {NodeID: "a", ReportedAt: time.Now()}}
	c.rec.reconcile(context.Background())
	if len(a.removed) != 0 {
		t.Fatalf("removed %v while the other replica was not known to run", a.removed)
	}
	c.cycle()
	if len(a.removed) != 1 || len(spare.placements()) != 1 {
		t.Fatalf("removed %v, c placed %v", a.removed, spare.placements())
	}
}
