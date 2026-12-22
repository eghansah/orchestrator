package control

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func sized(id string, cpus uint32, gib uint64) types.Node {
	return types.Node{ID: id, Status: types.NodeHealthy,
		Resources: types.NodeResources{CPUCores: cpus, MemoryBytes: gib << 30}}
}

func limited(id, node string, millis uint32, gib uint64) types.Workload {
	return types.Workload{ID: id, NodeID: node, Kind: types.KindContainer, Phase: types.PhaseRunning,
		Container: &types.ContainerSpec{Name: id, Image: "x", CPUMillis: millis, MemoryBytes: gib << 30}}
}

func TestSelectNodeByRoom(t *testing.T) {
	state := internraft.ClusterState{
		Nodes: map[string]types.Node{"a": sized("a", 4, 8), "b": sized("b", 4, 16), "c": sized("c", 8, 0)},
		Workloads: map[string]types.Workload{
			"held":    limited("held", "b", 1000, 2),
			"one":     limited("one", "a", 0, 0),
			"two":     limited("two", "a", 0, 0),
			"stopped": func() types.Workload { w := limited("stopped", "a", 4000, 8); w.Phase = types.PhaseStopped; return w }(),
		},
	}
	pick := func(millis, gib uint64) (string, error) {
		n, err := selectNode(state, types.Workload{Container: &types.ContainerSpec{CPUMillis: uint32(millis), MemoryBytes: gib << 30}}, nil)
		return n.ID, err
	}
	for _, tc := range []struct {
		millis, gib uint64
		want        string
		why         string
	}{
		{0, 0, "c", "no limits: the fewest workloads"},
		{0, 4, "b", "leaves b at 6/16 and a at 4/8; c has not reported memory"},
		{4000, 0, "c", "the biggest CPU count has the most room"},
		{0, 9, "b", "only b has 9 GiB free"},
	} {
		if got, err := pick(tc.millis, tc.gib); err != nil || got != tc.want {
			t.Errorf("%d millis, %d GiB: got %q, %v; want %q (%s)", tc.millis, tc.gib, got, err, tc.want, tc.why)
		}
	}
	_, err := pick(0, 15)
	if err == nil || !strings.Contains(err.Error(), "b has 14GiB of memory free") {
		t.Errorf("too big: %v", err)
	}
}

func submitLimited(t *testing.T, c *cluster, name string, gib uint64, replicas int) (string, bool, string) {
	t.Helper()
	wl := types.Workload{ID: name, Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: name, Image: "x", Replicas: replicas, MemoryBytes: gib << 30}}
	resp, err := c.ctrl.scheduleAndPlace(context.Background(), wl)
	if err != nil {
		t.Fatal(err)
	}
	return c.peer.State().Workloads[name].NodeID, resp.Accepted, resp.Reason
}

// sizedCluster has nodes a and b with 8 GiB each, all running this version.
func sizedCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	c.addNode("a")
	c.addNode("b")
	c.upgraded()
	for _, id := range []string{"a", "b"} {
		if _, err := c.peer.UpdateNodeResources(id, types.NodeResources{CPUCores: 4, MemoryBytes: 8 << 30}); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestSubmitReservesMemory(t *testing.T) {
	c := sizedCluster(t)
	first, ok, _ := submitLimited(t, c, "one", 6, 1)
	second, ok2, _ := submitLimited(t, c, "two", 6, 1)
	if !ok || !ok2 || first == second {
		t.Fatalf("placed on %q and %q", first, second)
	}
	_, accepted, reason := submitLimited(t, c, "three", 6, 1)
	if accepted || !strings.Contains(reason, "no node has room") {
		t.Fatalf("accepted %v: %q", accepted, reason)
	}
	if _, stored := c.peer.State().Workloads["three"]; stored {
		t.Fatal("a refused workload was stored")
	}
}

func TestReplicasWaitForRoom(t *testing.T) {
	c := sizedCluster(t)
	submitLimited(t, c, "big", 6, 1)
	submitLimited(t, c, "web", 4, 2)
	c.converge()
	placed := replicaChildren(c.peer.State(), c.peer.State().Workloads["web"])
	if len(placed) != 2 {
		t.Fatalf("%d replicas placed; both fit on the empty node", len(placed))
	}
	submitLimited(t, c, "more", 4, 2)
	c.converge()
	if n := len(replicaChildren(c.peer.State(), c.peer.State().Workloads["more"])); n != 0 {
		t.Fatalf("%d replicas placed with no room left", n)
	}
	if why := c.ctrl.placeError("more"); !strings.Contains(why, "no node has room") {
		t.Fatalf("parent says %q", why)
	}
}

func TestResizeThatDoesNotFitStopsNothing(t *testing.T) {
	c := sizedCluster(t)
	node, _, _ := submitLimited(t, c, "db", 4, 1)
	old := c.peer.State().Workloads["db"]
	spec := *old.Container
	spec.MemoryBytes = 9 << 30
	_, err := c.ctrl.replaceInPlace(context.Background(), old,
		types.Workload{Kind: types.KindContainer, Container: &spec}, replaceOptions{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v", err)
	}
	if got := c.peer.State().Workloads["db"]; got.Revision != old.Revision || len(c.nodes[node].removed) != 0 {
		t.Fatal("something changed")
	}
	// Asking it of the whole cluster, with db itself out of the way.
	if err := c.ctrl.CheckCapacity(types.Workload{Kind: types.KindContainer, Container: &spec}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CheckCapacity: %v", err)
	}
}
