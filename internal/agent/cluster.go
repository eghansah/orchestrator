package agent

import "github.com/eghansah/orchestrator/pkg/types"

// Cluster is everything the agent reads from cluster state. A voting node
// answers from its Raft replica (*raft.Peer). A worker, which holds no replica,
// will answer from what the control plane has sent it (see
// docs/worker-roles-plan.md), so add here only what a worker may be given.
type Cluster interface {
	// RegistryCABundle is the PEM bundle of CAs trusted for image registries.
	RegistryCABundle() string
	// Workload returns the committed record of one workload.
	Workload(id string) (types.Workload, bool)
	// AssignedStacks returns the stacks assigned to a node, as workload ID →
	// stack name.
	AssignedStacks(nodeID string) map[string]string
	// CronFiring returns the committed record of one firing.
	CronFiring(id string) (types.CronFiring, bool)
}
