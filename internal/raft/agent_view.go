package raft

import "github.com/eghansah/orchestrator/pkg/types"

// The reads a node's agent needs from cluster state (agent.Cluster), answered
// from this node's replica.

// RegistryCABundle is the PEM bundle of CAs trusted for image registries.
func (p *Peer) RegistryCABundle() string {
	return types.RegistryTrustBundle(p.State().TrustedCAs)
}

// Workload returns the committed record of one workload.
func (p *Peer) Workload(id string) (types.Workload, bool) {
	wl, ok := p.State().Workloads[id]
	return wl, ok
}

// AssignedStacks returns the stacks assigned to a node, as workload ID → stack
// name.
func (p *Peer) AssignedStacks(nodeID string) map[string]string {
	stacks := make(map[string]string)
	for id, wl := range p.State().Workloads {
		if wl.NodeID == nodeID && wl.Kind == types.KindStack && wl.Stack != nil {
			stacks[id] = wl.Stack.Name
		}
	}
	return stacks
}

// CronFiring returns the committed record of one firing.
func (p *Peer) CronFiring(id string) (types.CronFiring, bool) {
	fr, ok := p.State().CronFirings[id]
	return fr, ok
}
