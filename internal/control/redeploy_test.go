package control

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/pkg/types"
)

func dbSpec(image string, replicas int) types.Workload {
	return types.Workload{Kind: types.KindContainer, Container: &types.ContainerSpec{
		Name: "db", Image: image, Replicas: replicas,
		Volumes: []types.VolumeMount{{Source: "data", Target: "/data"}},
	}}
}

// redeployCluster has "db" running on node b, although a is emptier and sorts first.
func redeployCluster(t *testing.T, stored types.Workload) (c *cluster, a, b *fakeNode) {
	t.Helper()
	c = newCluster(t)
	a, b = c.addNode("a"), c.addNode("b")
	c.upgraded()
	stored.ID, stored.NodeID, stored.Phase = "w", "b", types.PhaseRunning
	if _, err := c.peer.CreateWorkload(stored); err != nil {
		t.Fatal(err)
	}
	return c, a, b
}

func TestRedeployWithVolumesStaysOnItsNode(t *testing.T) {
	// An unchanged spec must still recreate the container.
	for _, image := range []string{"v2", "v1"} {
		c, a, b := redeployCluster(t, dbSpec("v1", 1))
		resp, handled, err := c.ctrl.RedeployKeepingData(context.Background(), dbSpec(image, 1))
		if !handled || err != nil || !resp.Accepted || resp.WorkloadId != "w" {
			t.Fatalf("%s: handled %v, %v, %v", image, handled, resp, err)
		}
		got := c.peer.State().Workloads["w"]
		if got.NodeID != "b" || got.Phase != types.PhaseRunning || got.Container.Image != image {
			t.Errorf("%s: node %s, phase %v, image %s", image, got.NodeID, got.Phase, got.Container.Image)
		}
		if !slices.Equal(b.removed, []string{"w"}) || !slices.Equal(b.placements(), []string{"w"}) || len(a.placements()) != 0 {
			t.Errorf("%s: b removed %v placed %v, a placed %v", image, b.removed, b.placements(), a.placements())
		}
	}
}

func TestRedeployRefusesWhatWouldLoseData(t *testing.T) {
	stack := types.Workload{Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "db", ComposeYAML: "services: {}"}}
	for name, tc := range map[string]struct {
		next  types.Workload
		setup func(c *cluster)
	}{
		"scaled to several": {next: dbSpec("v2", 2)},
		"turned into stack": {next: stack},
		"node unreachable": {next: dbSpec("v2", 1), setup: func(c *cluster) {
			c.setNode(types.Node{ID: "b", Address: "127.0.0.1:1", Status: types.NodeUnreachable, ProtocolVersion: types.ProtocolVersion})
		}},
	} {
		c, a, b := redeployCluster(t, dbSpec("v1", 1))
		if tc.setup != nil {
			tc.setup(c)
		}
		before := c.peer.State().Workloads["w"]
		_, handled, err := c.ctrl.RedeployKeepingData(context.Background(), tc.next)
		if !handled || status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: handled %v, err %v", name, handled, err)
		}
		if got := c.peer.State().Workloads["w"]; got.Revision != before.Revision || len(b.removed)+len(a.placements())+len(b.placements()) != 0 {
			t.Errorf("%s: something changed", name)
		}
	}
}

func TestRedeployLeavesWorkloadsWithoutVolumesToTheCaller(t *testing.T) {
	plain := dbSpec("v1", 1)
	plain.Container.Volumes = nil
	c, _, b := redeployCluster(t, plain)
	if _, handled, err := c.ctrl.RedeployKeepingData(context.Background(), dbSpec("v2", 1)); handled || err != nil {
		t.Fatalf("handled %v, %v", handled, err)
	}
	if len(b.removed) != 0 {
		t.Fatalf("removed %v", b.removed)
	}
}

func TestRedeployOfReplicasWithVolumesRolls(t *testing.T) {
	c := newCluster(t)
	c.addNode("a")
	c.addNode("b")
	c.upgraded()
	parent := dbSpec("v1", 2)
	parent.ID = "p"
	if _, err := c.peer.CreateWorkload(parent); err != nil {
		t.Fatal(err)
	}
	resp, handled, err := c.ctrl.RedeployKeepingData(context.Background(), dbSpec("v2", 2))
	if !handled || err != nil || !resp.Accepted {
		t.Fatalf("handled %v, %v, %v", handled, resp, err)
	}
	if got := c.peer.State().Workloads["p"]; got.Rollout != 1 || got.Container.Image != "v2" {
		t.Fatalf("parent: rollout %d, image %s", got.Rollout, got.Container.Image)
	}
}
