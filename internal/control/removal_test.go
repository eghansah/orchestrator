package control

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// A failed teardown keeps the record in PhaseRemoving, and the reconciler
// finishes the removal once the node accepts it.
func TestFailedRemovalIsRetriedByReconciler(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	wl := types.Workload{ID: "s1", Kind: types.KindStack, Phase: types.PhasePending,
		Stack: &types.ComposeStackSpec{Name: "shop", ComposeYAML: "services: {}\n"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	c.converge()

	node.setFailRemove(true)
	resp, err := c.ctrl.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{WorkloadId: "s1"})
	if err != nil || resp.Accepted || !strings.Contains(resp.Reason, "compose down: boom") {
		t.Fatalf("remove = %v, %v; want rejected with the agent's error", resp, err)
	}
	if got := c.peer.State().Workloads["s1"]; got.Phase != types.PhaseRemoving {
		t.Fatalf("phase after failed removal = %v, want removing", got.Phase)
	}

	// While removing, reconciling neither re-places nor drops it.
	placed := len(node.placements())
	c.converge()
	if got, ok := c.peer.State().Workloads["s1"]; !ok || got.Phase != types.PhaseRemoving {
		t.Fatalf("after reconcile with failing node: present=%v phase=%v", ok, got.Phase)
	}
	if len(node.placements()) != placed {
		t.Fatal("reconciler re-placed a workload being removed")
	}

	node.setFailRemove(false)
	c.rec.reconcile(context.Background())
	if _, ok := c.peer.State().Workloads["s1"]; ok {
		t.Fatal("record still present after the retried teardown succeeded")
	}
}

// A replica parent is kept until every child's teardown succeeded.
func TestReplicaParentKeptUntilChildrenRemoved(t *testing.T) {
	c := newCluster(t)
	for i := range 2 {
		c.addNode(fmt.Sprintf("n%d", i))
	}
	c.submitReplicated("p", "web", 2)
	c.converge()

	failing := c.nodes[c.children("p")["p-r0"].NodeID]
	failing.setFailRemove(true)
	resp, err := c.ctrl.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{WorkloadId: "p"})
	if err != nil || resp.Accepted {
		t.Fatalf("remove = %v, %v; want rejected", resp, err)
	}
	state := c.peer.State()
	if state.Workloads["p"].Phase != types.PhaseRemoving || state.Workloads["p-r0"].Phase != types.PhaseRemoving {
		t.Fatalf("parent/child phases = %v/%v, want removing", state.Workloads["p"].Phase, state.Workloads["p-r0"].Phase)
	}
	if _, ok := state.Workloads["p-r1"]; ok {
		t.Fatal("child on the healthy node should be gone")
	}

	c.converge()
	if _, ok := c.children("p")["p-r1"]; ok {
		t.Fatal("reconciler recreated a child of a parent being removed")
	}

	failing.setFailRemove(false)
	c.rec.reconcile(context.Background())
	if n := len(c.peer.State().Workloads); n != 0 {
		t.Fatalf("%d records left after the retry", n)
	}
}

// A workload whose node has left the cluster has nothing reachable to tear
// down, so its record is dropped instead of staying removing forever.
func TestRemovalOfWorkloadOnDepartedNode(t *testing.T) {
	c := newCluster(t)
	wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: "gone",
		Container: &types.ContainerSpec{Name: "web", Image: "nginx"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	resp, err := c.ctrl.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{WorkloadId: "w1"})
	if err != nil || !resp.Accepted {
		t.Fatalf("remove = %v, %v", resp, err)
	}
	if _, ok := c.peer.State().Workloads["w1"]; ok {
		t.Fatal("record kept for a workload on a departed node")
	}
}

// A writer holding a snapshot from before the removal (e.g. a reconciler
// mid-placement) cannot move a removing workload back to another phase.
func TestRemovingWorkloadCannotBeResurrected(t *testing.T) {
	c := newCluster(t)
	wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhaseRemoving,
		Container: &types.ContainerSpec{Name: "web", Image: "nginx"}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	wl.Phase = types.PhaseScheduled
	if err := c.peer.ApplyWorkload(wl); err == nil {
		t.Fatal("removing -> scheduled was accepted")
	}
	if got := c.peer.State().Workloads["w1"].Phase; got != types.PhaseRemoving {
		t.Fatalf("phase = %v, want removing", got)
	}
}
