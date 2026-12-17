package control

import (
	"context"
	"errors"
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// upgraded registers every node as current, which turns checked writes on.
func (c *cluster) upgraded() {
	c.t.Helper()
	for _, n := range c.peer.State().Nodes {
		n.ProtocolVersion = types.ProtocolVersion
		c.setNode(n)
	}
}

func TestSlowPlacementDoesNotRevertNewerSpec(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("a")
	c.upgraded()
	// The spec changes while the image is still being pulled.
	node.onPlace = func() {
		wl := c.peer.State().Workloads["w"]
		spec := *wl.Container
		spec.Image = "nginx:new"
		wl.Container = &spec
		wl.Phase = types.PhasePending
		if _, err := c.peer.UpdateWorkload(wl); err != nil {
			t.Error(err)
		}
	}
	applyWL(c, types.Workload{ID: "w", Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: "w", Image: "nginx:old"}})

	c.rec.reconcile(context.Background())
	got := c.peer.State().Workloads["w"]
	if got.Container.Image != "nginx:new" || got.Phase != types.PhasePending {
		t.Fatalf("newer spec overwritten: image %s, phase %v", got.Container.Image, got.Phase)
	}
}

func TestStaleAndRemovedWritesAreRefused(t *testing.T) {
	c := newCluster(t)
	c.addNode("a")
	c.upgraded()
	first, err := c.peer.CreateWorkload(onNode("w", "a", types.PhaseRunning))
	if err != nil || first.Revision == 0 {
		t.Fatalf("create: %v, revision %d", err, first.Revision)
	}
	second, err := c.peer.UpdateWorkload(first)
	if err != nil || second.Revision <= first.Revision {
		t.Fatalf("update: %v, revision %d", err, second.Revision)
	}
	stale := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, internraft.ErrStaleWorkload) {
			t.Errorf("%s: %v, want a stale write", what, err)
		}
	}
	_, err = c.peer.UpdateWorkload(first)
	stale("old revision", err)
	_, err = c.peer.CreateWorkload(first)
	stale("create over existing", err)
	if err := c.peer.RemoveWorkload("w"); err != nil {
		t.Fatal(err)
	}
	_, err = c.peer.UpdateWorkload(second)
	stale("removed workload", err)
	if _, ok := c.peer.State().Workloads["w"]; ok {
		t.Error("removed workload came back")
	}
}

// Removal tears down the workload where it is now, not where the caller saw it.
func TestRemovalUsesCurrentRecord(t *testing.T) {
	c := newCluster(t)
	a, b := c.addNode("a"), c.addNode("b")
	c.upgraded()
	old, err := c.peer.CreateWorkload(onNode("w", "a", types.PhaseRunning))
	if err != nil {
		t.Fatal(err)
	}
	moved := old
	moved.NodeID = "b"
	if _, err := c.peer.UpdateWorkload(moved); err != nil {
		t.Fatal(err)
	}
	if err := c.ctrl.removeWorkloads(context.Background(), []types.Workload{old}); err != nil {
		t.Fatal(err)
	}
	if len(a.removed) != 0 || len(b.removed) != 1 {
		t.Fatalf("removed on a %v, on b %v", a.removed, b.removed)
	}
}

// Rolling a replica that has volumes must not move it to another node, even
// when a free one is available.
func TestReplicaWithVolumesRollsInPlace(t *testing.T) {
	c := newCluster(t)
	for _, id := range []string{"a", "b", "c"} {
		c.addNode(id)
	}
	c.upgraded()
	applyWL(c, withVolume(types.Workload{ID: "p", Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: "db", Image: "v1", Replicas: 2}}, false))
	rec := c.rec
	rec.actual = reportedReplicas{peer: c.peer}
	cycle := func() { rec.reconcile(context.Background()) }
	for range 4 {
		cycle()
	}
	before := c.children("p")
	// Load the replicas' nodes so that a fresh placement would prefer the third.
	for id, child := range before {
		for _, n := range []string{"x", "y"} {
			applyWL(c, onNode(id+n, child.NodeID, types.PhaseStopped))
		}
	}
	parent := c.peer.State().Workloads["p"]
	spec := *parent.Container
	spec.Image = "v2"
	parent.Container = &spec
	parent.Rollout++
	if _, err := c.peer.UpdateWorkload(parent); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		cycle()
	}
	after := c.children("p")
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("children %d then %d", len(before), len(after))
	}
	for id, child := range after {
		if child.NodeID != before[id].NodeID || child.Container.Image != "v2" || child.Phase != types.PhaseRunning {
			t.Errorf("%s: node %s→%s image %s phase %v", id, before[id].NodeID, child.NodeID, child.Container.Image, child.Phase)
		}
	}
}
