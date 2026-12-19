package raft

import (
	"github.com/eghansah/orchestrator/pkg/types"
)

// parseComposeContainerPorts scans a compose YAML string for port declarations
// and returns one PortAllocation per unique container port with AllocatedPort=0.
// AllocatedPort is filled in by the FSM from the port pool, the same way
// container workloads are handled.
//
// Both short-form strings and bare integers are supported:
//
//	"80"                → ContainerPort 80
//	"80/tcp"            → ContainerPort 80, Protocol tcp
//	"8080:80"           → ContainerPort 80  (host side ignored; FSM reassigns)
//	"8080:80/tcp"       → ContainerPort 80
//	"127.0.0.1:8080:80" → ContainerPort 80
//
// Long-form entries (target:/protocol:) are read too; ranges and variables are
// not supported and are rejected on submission.
// parseComposeContainerPorts returns one PortAllocation per port declaration
// line. It does NOT deduplicate across services — two services each exposing
// port 80 produce two entries so each gets its own loopback binding.
func parseComposeContainerPorts(yaml string) []types.PortAllocation {
	// Problems are ignored here on purpose: this runs when the FSM applies
	// committed commands, which must never fail. Submission rejects them first
	// (types.ValidateComposePorts).
	ports, _, _ := types.ComposePorts(yaml)
	out := make([]types.PortAllocation, 0, len(ports))
	for _, p := range ports {
		out = append(out, types.PortAllocation{ContainerPort: p.ContainerPort, Protocol: p.Protocol})
	}
	return out
}
