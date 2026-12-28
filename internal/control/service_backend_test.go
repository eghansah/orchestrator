package control

import (
	"strings"
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestBackendProblem(t *testing.T) {
	state := internraft.ClusterState{Workloads: map[string]types.Workload{
		"w": {ID: "w", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "mystack"},
			PortAllocations: []types.PortAllocation{{ContainerPort: 80, AllocatedPort: 30000}}},
	}}
	if got := BackendProblem(state, "web.mystack", 80); got != "" {
		t.Fatal(got)
	}
	if got := BackendProblem(state, "db.mystack", 5432); !strings.Contains(got, "no host port") {
		t.Fatal(got)
	}
	if got := BackendProblem(state, "gone", 80); !strings.Contains(got, "not found") {
		t.Fatal(got)
	}
}
