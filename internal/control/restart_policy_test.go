package control

import (
	"context"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestRestartPolicy(t *testing.T) {
	cases := []struct {
		policy    types.RestartPolicy
		exitCode  int
		wantPhase types.WorkloadPhase
		restarted bool
	}{
		{"", 0, types.PhaseRunning, true},
		{types.RestartAlways, 1, types.PhaseRunning, true},
		{types.RestartOnFailure, 1, types.PhaseRunning, true},
		{types.RestartOnFailure, 0, types.PhaseStopped, false},
		{types.RestartNever, 1, types.PhaseStopped, false},
		{types.RestartNever, 0, types.PhaseStopped, false},
	}
	for _, tc := range cases {
		c := newCluster(t)
		node := c.addNode("n0")
		actual := fixedActual{}
		c.rec = NewReconciler(c.ctrl, actual)
		wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: "n0",
			PlacedAt:  time.Now().Add(-time.Minute),
			Container: &types.ContainerSpec{Name: "job", Image: "alpine", RestartPolicy: tc.policy}}
		if err := c.peer.ApplyWorkload(wl); err != nil {
			t.Fatal(err)
		}
		actual["n0"] = types.ActualWorkloadState{NodeID: "n0", ReportedAt: time.Now(), Containers: []types.ActualContainer{
			{WorkloadID: "w1", Name: "job", State: types.StateExited, ExitCode: tc.exitCode}}}

		c.rec.reconcile(context.Background())
		got := c.peer.State().Workloads["w1"]
		if got.Phase != tc.wantPhase || got.NodeID != "n0" || (len(node.placements()) == 1) != tc.restarted {
			t.Errorf("policy %q exit %d: phase %v node %q placements %d; want %v, restarted=%v",
				tc.policy, tc.exitCode, got.Phase, got.NodeID, len(node.placements()), tc.wantPhase, tc.restarted)
		}
	}
}

// A stopped workload whose container is started again (e.g. from the
// console) goes back to running.
func TestStoppedWorkloadStartedByHandIsRunning(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	actual := fixedActual{"n0": {NodeID: "n0", ReportedAt: time.Now(),
		Containers: []types.ActualContainer{{WorkloadID: "w1", Name: "job", State: types.StateRunning}}}}
	c.rec = NewReconciler(c.ctrl, actual)
	wl := types.Workload{ID: "w1", Kind: types.KindContainer, Phase: types.PhaseStopped, NodeID: "n0",
		Container: &types.ContainerSpec{Name: "job", Image: "alpine", RestartPolicy: types.RestartNever}}
	if err := c.peer.ApplyWorkload(wl); err != nil {
		t.Fatal(err)
	}
	c.rec.reconcile(context.Background())
	if got := c.peer.State().Workloads["w1"].Phase; got != types.PhaseRunning {
		t.Fatalf("phase = %v, want running", got)
	}
}

func TestRestartPolicyValidation(t *testing.T) {
	for _, p := range []types.RestartPolicy{"", "always", "on-failure", "never"} {
		if err := p.Validate(); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if err := types.RestartPolicy("unless-stopped").Validate(); err == nil {
		t.Error("unless-stopped accepted")
	}
}
