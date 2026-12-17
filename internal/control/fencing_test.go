package control

import (
	"context"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

func withVolume(wl types.Workload, relocatable bool) types.Workload {
	spec := *wl.Container
	spec.Volumes = []types.VolumeMount{{Source: "data", Target: "/data"}}
	spec.Relocatable = relocatable
	wl.Container = &spec
	return wl
}

func applyWL(c *cluster, wl types.Workload) {
	c.t.Helper()
	if err := c.peer.ApplyWorkload(wl); err != nil {
		c.t.Fatal(err)
	}
}

func onNode(id, node string, phase types.WorkloadPhase) types.Workload {
	return types.Workload{ID: id, Kind: types.KindContainer, Phase: phase, NodeID: node,
		PlacedAt: time.Now().Add(-time.Hour), ScheduledAt: time.Now().Add(-time.Hour),
		Container: &types.ContainerSpec{Name: id, Image: "nginx"}}
}

func TestFencing(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(c *cluster) // registers the workload's node "a" (or not)
		wl       types.Workload
		deadFor  time.Duration // >0: --node-dead-after with a leader watching long enough
		wantMove bool
	}{
		{"failed, node removed", func(c *cluster) {}, onNode("w", "a", types.PhaseFailed), 0, true},
		{"failed, node removed, volumes", func(c *cluster) {}, withVolume(onNode("w", "a", types.PhaseFailed), false), 0, false},
		{"failed, node removed, volumes, relocatable", func(c *cluster) {}, withVolume(onNode("w", "a", types.PhaseFailed), true), 0, true},
		{"failed, node draining", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeDraining})
		}, onNode("w", "a", types.PhaseFailed), 0, true},
		{"failed, node unreachable", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeUnreachable})
		}, onNode("w", "a", types.PhaseFailed), 0, false},
		{"running, node silent, no dead-after", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeHealthy})
		}, onNode("w", "a", types.PhaseRunning), 0, false},
		{"running, node silent past dead-after", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeHealthy})
		}, onNode("w", "a", types.PhaseRunning), time.Minute, true},
		{"running, node removed", func(c *cluster) {}, onNode("w", "a", types.PhaseRunning), 0, true},
		{"running, node drained, still reporting", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeDraining})
			c.rec = NewReconciler(c.ctrl, fixedActual{"a": {NodeID: "a", ReportedAt: time.Now()}})
			c.rec.leaderSince = time.Now().Add(-time.Hour)
		}, onNode("w", "a", types.PhaseRunning), 0, false},
		{"running, node drained and silent", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeDraining})
			c.rec = NewReconciler(c.ctrl, fixedActual{"b": {NodeID: "b", ReportedAt: time.Now()}})
			c.rec.leaderSince = time.Now().Add(-time.Hour)
		}, onNode("w", "a", types.PhaseRunning), 0, true},
		{"replica with volumes, node removed", func(c *cluster) {}, func() types.Workload {
			wl := withVolume(onNode("w", "a", types.PhaseFailed), false)
			wl.GroupName = "grp"
			return wl
		}(), 0, false},
		{"replica with volumes, relocatable, node removed", func(c *cluster) {}, func() types.Workload {
			wl := withVolume(onNode("w", "a", types.PhaseFailed), true)
			wl.GroupName = "grp"
			return wl
		}(), 0, true},
		{"crashed on a drained node that still reports, relocatable volumes", func(c *cluster) {
			c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeDraining})
			c.rec = NewReconciler(c.ctrl, fixedActual{"a": {NodeID: "a", ReportedAt: time.Now()}})
			c.rec.leaderSince = time.Now().Add(-time.Hour)
		}, withVolume(onNode("w", "a", types.PhaseFailed), true), 0, false},
	}
	for _, tc := range cases {
		c := newCluster(t)
		healthy := c.addNode("b")
		tc.setup(c)
		if tc.deadFor > 0 {
			// b keeps reporting; only a falls silent.
			c.rec = NewReconciler(c.ctrl, fixedActual{"b": {NodeID: "b", ReportedAt: time.Now()}})
			c.rec.WithNodeDeadAfter(tc.deadFor)
			c.rec.leaderSince = time.Now().Add(-2 * tc.deadFor)
		}
		applyWL(c, tc.wl)

		c.rec.reconcile(context.Background())
		got := c.peer.State().Workloads["w"]
		moved := got.NodeID == "b" && len(healthy.placements()) == 1
		if moved != tc.wantMove {
			t.Errorf("%s: moved=%v (node %q phase %v), want moved=%v", tc.name, moved, got.NodeID, got.Phase, tc.wantMove)
		}
	}
}

// A freshly elected leader has no reports yet, so silence is not loss until
// it has watched for --node-dead-after itself.
func TestNewLeaderDoesNotTreatSilenceAsLoss(t *testing.T) {
	c := newCluster(t)
	healthy := c.addNode("b")
	c.setNode(types.Node{ID: "a", Address: "127.0.0.1:1", Status: types.NodeHealthy})
	c.rec.WithNodeDeadAfter(time.Minute)
	applyWL(c, onNode("w", "a", types.PhaseRunning))

	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["w"]; got.NodeID != "a" || len(healthy.placements()) != 0 {
		t.Fatalf("moved by a leader that just took over: node %q", got.NodeID)
	}
}

func TestHasVolumes(t *testing.T) {
	stack := func(yaml string) types.Workload {
		return types.Workload{Kind: types.KindStack, Stack: &types.ComposeStackSpec{ComposeYAML: yaml}}
	}
	cases := map[string]struct {
		wl   types.Workload
		want bool
	}{
		"plain container":   {onNode("w", "a", 0), false},
		"secret volume":     {types.Workload{Container: &types.ContainerSpec{Volumes: []types.VolumeMount{{Source: "tok", Target: "/run/secrets/tok", Type: types.VolumeTypeSecret}}}}, false},
		"data volume":       {withVolume(onNode("w", "a", 0), false), true},
		"stack, no volumes": {stack("services:\n  web:\n    image: nginx\n"), false},
		"stack, bind mount": {stack("services:\n  db:\n    image: postgres\n    volumes: [\"./data:/var/lib/postgresql/data\"]\n"), true},
		"stack, named":      {stack("services:\n  db:\n    image: postgres\nvolumes:\n  pg: {}\n"), true},
		"stack, unparsable": {stack("services: ["), true},
	}
	for name, tc := range cases {
		if got := hasVolumes(tc.wl); got != tc.want {
			t.Errorf("%s: hasVolumes = %v, want %v", name, got, tc.want)
		}
	}
}
