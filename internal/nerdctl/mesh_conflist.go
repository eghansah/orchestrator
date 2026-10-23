package nerdctl

import (
	"encoding/json"
	"fmt"
	"slices"
)

// IPAMRoute is one entry of a CNI host-local ipam "routes" list.
type IPAMRoute struct {
	Dst string `json:"dst"`
	GW  string `json:"gw,omitempty"`
}

// hasMeshRoute reports whether routes already contains the mesh-CIDR route via
// gw that injectMeshRoute installs. Used by EnsureMeshNetwork's staleness
// check so a mesh network whose conflist lost the route (e.g. recreated by
// hand) is rebuilt rather than trusted.
func hasMeshRoute(routes []IPAMRoute, meshCIDR, gw string) bool {
	for _, r := range routes {
		if r.Dst == meshCIDR && r.GW == gw {
			return true
		}
	}
	return false
}

// injectMeshRoute adds {"dst": meshCIDR, "gw": gw} to the bridge plugin's
// ipam.routes in a CNI conflist, returning the patched document. The mesh
// network is created --internal, so nerdctl emits no ipam routes at all and
// containers only get the connected /24 — without this route, traffic for the
// rest of the mesh CIDR would fall onto the bridge network's default route
// with a non-mesh source address and replies could never return. The injected
// route makes cross-node mesh traffic leave via the container's mesh
// interface (longest-prefix still lets the connected /24 win locally); the
// node's meshrouterd forwards the rest of the CIDR into wg0.
//
// The document is decoded generically so everything nerdctl stores in the
// conflist (nerdctlID, nerdctlLabels, the other plugins, mtu) passes through
// untouched. Returns changed=false when the route is already present.
func injectMeshRoute(conflist []byte, meshCIDR, gw string) (patched []byte, changed bool, err error) {
	var doc map[string]any
	if err := json.Unmarshal(conflist, &doc); err != nil {
		return nil, false, fmt.Errorf("parse conflist: %w", err)
	}
	plugins, ok := doc["plugins"].([]any)
	if !ok {
		return nil, false, fmt.Errorf("conflist has no plugins list")
	}
	for _, p := range plugins {
		plugin, ok := p.(map[string]any)
		if !ok || plugin["type"] != "bridge" {
			continue
		}
		ipam, ok := plugin["ipam"].(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("bridge plugin has no ipam config")
		}
		routes, _ := ipam["routes"].([]any)
		for _, r := range routes {
			route, ok := r.(map[string]any)
			if ok && route["dst"] == meshCIDR && route["gw"] == gw {
				return conflist, false, nil
			}
		}
		ipam["routes"] = append(routes, map[string]any{"dst": meshCIDR, "gw": gw})
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return nil, false, fmt.Errorf("re-encode conflist: %w", err)
		}
		return out, true, nil
	}
	return nil, false, fmt.Errorf("no bridge plugin in conflist")
}

// networksLabel is the label nerdctl sets on every container recording, as a
// JSON array, the networks it was created with. Unlike NetworkSettings (only
// populated while running), it identifies a stopped container's networks too —
// and stopped containers also block `nerdctl network rm`.
const networksLabel = "nerdctl/networks"

// attachedToNetwork reports whether the inspected container was created on
// netName, preferring the nerdctl/networks label (present for stopped
// containers too) and falling back to the runtime NetworkSettings map.
func attachedToNetwork(r ContainerInspectResult, netName string) bool {
	if raw := r.Config.Labels[networksLabel]; raw != "" {
		var nets []string
		if err := json.Unmarshal([]byte(raw), &nets); err == nil {
			return slices.Contains(nets, netName)
		}
	}
	_, ok := r.NetworkSettings.Networks[netName]
	return ok
}
