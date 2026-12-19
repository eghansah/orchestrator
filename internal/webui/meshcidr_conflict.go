package webui

import (
	"fmt"
	"net/netip"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/raft"
)

// checkMeshCIDROverlap warns when the cluster's mesh range overlaps a network
// this node really uses, an interface subnet or a route.
//
// The mesh sends everything inside its range into its tunnel, not only the /24
// each node owns. So a containers' route to a real network inside the range
// (a Tailscale peer, a VPN, a LAN) ends up in the tunnel and goes nowhere, and a
// carved /24 that equals a real subnet gives containers a gateway address that
// looks like the host's router but is not.
func checkMeshCIDROverlap(meshCIDR string) []string {
	if meshCIDR == "" {
		return nil
	}
	p, err := netip.ParsePrefix(meshCIDR)
	if err != nil {
		return nil
	}
	var warnings []string
	for _, c := range meshcidr.HostConflicts(p.Masked()) {
		warnings = append(warnings, fmt.Sprintf(
			"This node's %s is on %s, which overlaps the cluster's mesh range (%s). Containers on the mesh "+
				"cannot reach that network: traffic for it is sent into the mesh tunnel instead. The range is "+
				"chosen when the cluster is created (--mesh-cidr, default %s), so to change it create the cluster "+
				"on a range that overlaps no node's real network.",
			c.What, c.Prefix, meshCIDR, meshcidr.Default))
	}
	return warnings
}

// meshOnThisNode reports whether this node takes part in the mesh, which is
// when it has been given a mesh subnet. A node without the mesh has nothing to
// collide with, so it is not warned.
func meshOnThisNode(st raft.ClusterState, nodeID string) bool {
	n, ok := st.Nodes[nodeID]
	return ok && n.MeshSubnet != ""
}
