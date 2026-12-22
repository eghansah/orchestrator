package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestAssignmentsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent", "assignments.json")
	start := func() *Agent {
		a := New(nil, Config{NodeID: "n1"})
		a.assignmentsPath = path
		a.loadAssignments()
		return a
	}

	a := start()
	a.workloads["web"] = types.Workload{ID: "web", Kind: types.KindContainer,
		Container:       &types.ContainerSpec{Name: "web", Env: []string{"PASSWORD=hunter2"}},
		PortAllocations: []types.PortAllocation{{AllocatedPort: 41000}}}
	a.workloads["shop"] = types.Workload{ID: "shop", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "shop"}}
	for id, revision := range map[string]uint64{"web": 4, "shop": 5, "gone": 9} { // gone: removed
		if reason := a.admitRevision(id, revision); reason != "" {
			t.Fatal(reason)
		}
	}

	b := start()
	for id, revision := range map[string]uint64{"web": 3, "gone": 8} {
		if b.admitRevision(id, revision) == "" {
			t.Errorf("%s: revision %d admitted after restart", id, revision)
		}
	}
	if reason := b.admitRevision("gone", 9); reason != "" {
		t.Errorf("a retry of the same revision was refused: %s", reason)
	}
	if got := b.publishedPort("web"); got != 41000 {
		t.Errorf("published port = %d, want 41000", got)
	}
	if got := b.ownedStacks(nil); len(got) != 1 || got["shop"] != "shop" {
		t.Errorf("owned stacks = %v", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hunter2") {
		t.Error("the saved file holds environment values")
	}
}
