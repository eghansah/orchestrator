package control

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// fixedActual reports whatever per-node state the test sets.
type fixedActual map[string]types.ActualWorkloadState

func (f fixedActual) AllStates() map[string]types.ActualWorkloadState { return f }

const shopYAML = `services:
  web:
    image: nginx
  migrate:
    image: alpine
    command: ["true"]
  debug:
    image: alpine
    profiles: ["debug"]
`

func svc(service, state string, code int) types.ActualContainer {
	return types.ActualContainer{ComposeProject: "shop", ComposeService: service, State: state, ExitCode: code}
}

func TestUnhealthyServices(t *testing.T) {
	wl := types.Workload{ID: "s1", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "shop", ComposeYAML: shopYAML}}
	cases := []struct {
		name     string
		services []types.ActualContainer
		want     []string
	}{
		{"all running, one-shot finished, profile service ignored",
			[]types.ActualContainer{svc("web", types.StateRunning, 0), svc("migrate", types.StateExited, 0)}, nil},
		{"service vanished",
			[]types.ActualContainer{svc("migrate", types.StateExited, 0)}, []string{"web"}},
		{"service crashed",
			[]types.ActualContainer{svc("web", types.StateExited, 137), svc("migrate", types.StateExited, 0)}, []string{"web"}},
		{"nothing left", nil, []string{"migrate", "web"}},
		{"report from a node without state", []types.ActualContainer{{ComposeService: "web", Status: "Up"}}, nil},
	}
	for _, tc := range cases {
		got := unhealthyServices(wl, types.ActualStack{WorkloadID: "s1", Services: tc.services})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	bad := wl
	bad.Stack = &types.ComposeStackSpec{Name: "shop", ComposeYAML: "services: ["}
	if got := unhealthyServices(bad, types.ActualStack{}); got != nil {
		t.Errorf("unparsable compose file: got %v, want nil", got)
	}
}

// A stack missing a service is re-placed on its own node, and a report taken
// before that placement does not trigger another one.
func TestStackWithVanishedServiceIsHealedInPlace(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	c.addNode("n1")
	actual := fixedActual{}
	c.rec = NewReconciler(c.ctrl, actual)

	wl := types.Workload{ID: "s1", Kind: types.KindStack, Phase: types.PhasePending, NodeID: "n0",
		Stack: &types.ComposeStackSpec{Name: "shop", ComposeYAML: shopYAML}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["s1"]; got.Phase != types.PhaseRunning || got.NodeID != "n0" {
		t.Fatalf("initial placement: phase %v node %q", got.Phase, got.NodeID)
	}

	report := func(at time.Time, services ...types.ActualContainer) {
		actual["n0"] = types.ActualWorkloadState{NodeID: "n0", ReportedAt: at,
			Stacks: []types.ActualStack{{WorkloadID: "s1", Name: "shop", Services: services}}}
	}

	// A report older than the placement says nothing about it.
	report(time.Now().Add(-time.Minute), svc("migrate", types.StateExited, 0))
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["s1"].Phase; got != types.PhaseRunning {
		t.Fatalf("pre-placement report changed phase to %v", got)
	}

	// web vanishes: marked failed, then re-placed on n0.
	report(time.Now().Add(time.Second), svc("migrate", types.StateExited, 0))
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["s1"].Phase; got != types.PhaseFailed {
		t.Fatalf("phase with web missing = %v, want failed", got)
	}
	before := len(node.placements())
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["s1"]; got.Phase != types.PhaseRunning || got.NodeID != "n0" {
		t.Fatalf("after heal: phase %v node %q, want running on n0", got.Phase, got.NodeID)
	}
	if len(node.placements()) != before+1 {
		t.Fatal("stack was not re-placed on its node")
	}

	// Healthy report: left alone.
	report(time.Now().Add(2*time.Second), svc("web", types.StateRunning, 0), svc("migrate", types.StateExited, 0))
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["s1"].Phase; got != types.PhaseRunning {
		t.Fatalf("healthy stack phase = %v", got)
	}
}
