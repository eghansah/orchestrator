// Package nettroubleshoot analyzes a node's nerdctl networking setup and can
// run throwaway connectivity tests from any of its networks. It exists
// because a mesh-network routing bug (double default route between "bridge"
// and the mesh overlay) turned out to have a sibling failure mode — a
// nerdctl network's own subnet colliding with a real LAN — that's invisible
// without something that actually enumerates and cross-checks the node's
// networks against its real interfaces. Used by both `ctl network
// troubleshoot` (internal/control) and the web UI's on-demand diagnostics
// page (internal/webui), so the logic lives here once, node-local, with no
// gRPC/HTTP dependency of its own.
package nettroubleshoot

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/eghansah/orchestrator/internal/nerdctl"
)

// NetworkInfo summarizes one nerdctl network's routing posture.
type NetworkInfo struct {
	Name         string `json:"name"`
	Subnet       string `json:"subnet"`
	Gateway      string `json:"gateway"`
	BridgeDevice string `json:"bridge_device"`
	// Internal is true when the network was created --internal, i.e. it does
	// NOT inject its own competing 0.0.0.0/0 default route or masquerade —
	// the property EnsureMeshNetwork relies on for mesh0 (internal/nerdctl).
	Internal bool `json:"internal"`
}

// OverlapWarning flags a nerdctl network's subnet colliding with a real host
// interface: containers on that network will treat real LAN traffic as an
// on-link peer instead of routing it out, so it silently never arrives.
type OverlapWarning struct {
	Network       string `json:"network"`
	NetworkSubnet string `json:"network_subnet"`
	Interface     string `json:"interface"`
	InterfaceCIDR string `json:"interface_cidr"`
}

// ConnResult is the outcome of one connectivity test run from a given
// network (or set of networks, attached together) to Target.
type ConnResult struct {
	Networks  []string `json:"networks"`
	Target    string   `json:"target"`
	Success   bool     `json:"success"`
	LatencyMs int64    `json:"latency_ms,omitempty"`
	Error     string   `json:"error,omitempty"`
	Addrs     []string `json:"addrs,omitempty"`
	Routes    []string `json:"routes,omitempty"`
}

// Report bundles a full troubleshooting run: what Analyze found, plus
// whatever connectivity tests were requested alongside it.
type Report struct {
	GeneratedAt time.Time        `json:"generated_at"`
	Networks    []NetworkInfo    `json:"networks"`
	Overlaps    []OverlapWarning `json:"overlaps"`
	ConnTests   []ConnResult     `json:"conn_tests,omitempty"`
}

// Analyze enumerates every nerdctl network in the client's namespace and
// cross-checks each one's subnet against this node's real network
// interfaces. Networks that can't be inspected (e.g. the pseudo-networks
// "host"/"none", which aren't CNI-backed) are skipped.
func Analyze(ctx context.Context, nc *nerdctl.Client) (*Report, error) {
	nets, err := nc.ListNetworks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	hostSubnets, err := hostInterfaceSubnets()
	if err != nil {
		return nil, fmt.Errorf("list host interfaces: %w", err)
	}

	// Networks/Overlaps start as non-nil empty slices, not nil, so a clean
	// run (the common case — no networks or no subnet collisions) serializes
	// as JSON "[]" rather than "null"; the web UI indexes .length on both
	// unconditionally.
	report := &Report{GeneratedAt: time.Now(), Networks: []NetworkInfo{}, Overlaps: []OverlapWarning{}}
	for _, n := range nets {
		detail, err := nc.InspectNetwork(ctx, n.Name)
		if err != nil || len(detail.IPAM.Config) == 0 {
			continue // not a real CNI network (e.g. "host"/"none"), or unreadable
		}

		info := NetworkInfo{
			Name:    n.Name,
			Subnet:  detail.IPAM.Config[0].Subnet,
			Gateway: detail.IPAM.Config[0].Gateway,
		}
		if native, err := nc.NetworkNative(ctx, n.Name); err == nil {
			info.BridgeDevice = native.BridgeDevice
			info.Internal = native.Internal
		}
		report.Networks = append(report.Networks, info)

		if info.Subnet == "" {
			continue
		}
		_, netCIDR, err := net.ParseCIDR(info.Subnet)
		if err != nil {
			continue
		}
		for _, hs := range hostSubnets {
			if !CIDRsOverlap(netCIDR, hs.Net) {
				continue
			}
			report.Overlaps = append(report.Overlaps, OverlapWarning{
				Network:       n.Name,
				NetworkSubnet: info.Subnet,
				Interface:     hs.Iface,
				InterfaceCIDR: hs.Net.String(),
			})
		}
	}
	return report, nil
}

// DefaultNetworkCombos returns one connectivity-test combo per individual
// network in report, plus — if both exist — "bridge"+"mesh0" attached
// together, matching how real workloads are actually attached (see
// buildRunArgs in internal/nerdctl). Testing them separately as well as
// together is what actually isolates which network is at fault.
func DefaultNetworkCombos(report *Report) [][]string {
	var combos [][]string
	hasBridge, hasMesh := false, false
	for _, n := range report.Networks {
		combos = append(combos, []string{n.Name})
		switch n.Name {
		case "bridge":
			hasBridge = true
		case "mesh0":
			hasMesh = true
		}
	}
	if hasBridge && hasMesh {
		combos = append(combos, []string{"bridge", "mesh0"})
	}
	return combos
}
