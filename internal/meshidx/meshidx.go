// Package meshidx aggregates container mesh IPs (mesh0 / WireGuard overlay
// addresses) by workload or replica-group name, so that ingressd and proxyd
// can dial containers directly over the mesh instead of hopping through the
// front-desk proxy. See docs/mesh-network.md.
package meshidx

import (
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// MeshEntry maps a workload name (or replica group name) to the mesh IPs of
// all its live container instances across all nodes.
type MeshEntry struct {
	Name    string   `json:"name"`     // workload name, e.g. "web"
	MeshIPs []string `json:"mesh_ips"` // one IP per live container instance
}

// BuildMeshEntries aggregates mesh IPs for each workload (or replica group) from
// all nodes' actual state. The returned slice is ready to write into a config's
// MeshEntries field.
func BuildMeshEntries(allStates map[string]types.ActualWorkloadState, raftState internraft.ClusterState) []MeshEntry {
	// Map group-name (or workload name for non-replicated) → []mesh IPs.
	byName := map[string][]string{}
	for _, nodeState := range allStates {
		for _, c := range nodeState.Containers {
			if c.MeshIP == "" {
				continue
			}
			name := groupNameForID(c.WorkloadID, raftState)
			if name == "" {
				continue
			}
			byName[name] = append(byName[name], c.MeshIP)
		}
	}
	entries := make([]MeshEntry, 0, len(byName))
	for name, ips := range byName {
		entries = append(entries, MeshEntry{Name: name, MeshIPs: ips})
	}
	return entries
}

// GroupNameForWorkload returns the DNS/mesh-index name to use for a workload.
// Replicas use their GroupName (which equals the parent workload name);
// singletons use their own workload name.
func GroupNameForWorkload(wl types.Workload) string {
	if wl.GroupName != "" {
		return wl.GroupName
	}
	return wl.Name()
}

// groupNameForID looks up a workload by ID in Raft state and returns its
// mesh-index name via GroupNameForWorkload.
func groupNameForID(workloadID string, state internraft.ClusterState) string {
	wl, ok := state.Workloads[workloadID]
	if !ok {
		return ""
	}
	return GroupNameForWorkload(wl)
}
