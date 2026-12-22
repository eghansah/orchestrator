package agent

import (
	"maps"
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// A restarted agent (empty placement cache) still reports stacks assigned to
// it in Raft and stacks discovered from runtime labels, but not stacks
// assigned elsewhere.
func TestOwnedStacksSurviveAgentRestart(t *testing.T) {
	peer, err := internraft.NewInmemPeer("n1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	for _, wl := range []types.Workload{
		{ID: "mine", Kind: types.KindStack, NodeID: "n1", Stack: &types.ComposeStackSpec{Name: "shop"}},
		{ID: "theirs", Kind: types.KindStack, NodeID: "n2", Stack: &types.ComposeStackSpec{Name: "blog"}},
		{ID: "box", Kind: types.KindContainer, NodeID: "n1", Container: &types.ContainerSpec{Name: "box", Image: "alpine"}},
	} {
		if err := peer.ApplyWorkload(wl); err != nil {
			t.Fatal(err)
		}
	}
	a := New(nil, Config{NodeID: "n1", Cluster: peer})
	containers := []types.ActualContainer{
		{WorkloadID: "orphan", ComposeProject: "legacy", ComposeService: "api"}, // known only from labels
		{WorkloadID: "box", Name: "box"},                                       // standalone: not a stack
		{ComposeProject: "manual", ComposeService: "x"},                        // unmanaged compose project
	}

	got := a.ownedStacks(containers)
	want := map[string]string{"mine": "shop", "orphan": "legacy"}
	if !maps.Equal(got, want) {
		t.Fatalf("ownedStacks = %v, want %v", got, want)
	}
}
