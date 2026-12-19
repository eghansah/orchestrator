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
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/meshd"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/proxycfg"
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

	// DNS stage, reported separately from the connection: a failed lookup
	// is a discovery problem, not a tunnel failure. Empty for IP targets
	// and for probe images predating these fields.
	Resolver    string   `json:"resolver,omitempty"`
	ResolvedIPs []string `json:"resolved_ips,omitempty"`
	DNSError    string   `json:"dns_error,omitempty"`
	Dialed      string   `json:"dialed,omitempty"`
	ProbeFailed bool     `json:"probe_failed,omitempty"` // the probe container itself failed or timed out
	Stage       string   `json:"stage,omitempty"`        // FailureStage of a failed test
}

// FailureStage classifies a failed test so discovery, route/gateway,
// tunnel/UDP-forwarding and destination-listener failures are distinct.
func (c ConnResult) FailureStage() string {
	e := strings.ToLower(c.Error)
	switch {
	case c.Success:
		return ""
	case c.ProbeFailed:
		return "probe"
	case c.DNSError != "":
		return "discovery"
	case strings.Contains(e, "connection refused"):
		return "destination-listener" // the host answered; nothing listens on the port
	case strings.Contains(e, "no route to host"), strings.Contains(e, "network is unreachable"):
		return "route-gateway"
	case strings.Contains(e, "timeout"), strings.Contains(e, "timed out"):
		return "tunnel-or-forwarding" // packets left but nothing came back
	default:
		return "connect"
	}
}

// Report bundles a full troubleshooting run: what Analyze found, plus
// whatever connectivity tests were requested alongside it.
type Report struct {
	GeneratedAt time.Time        `json:"generated_at"`
	Networks    []NetworkInfo    `json:"networks"`
	Overlaps    []OverlapWarning `json:"overlaps"`
	ConnTests   []ConnResult     `json:"conn_tests,omitempty"`
	Mesh        *meshd.Status    `json:"mesh,omitempty"` // nil when the mesh is disabled on this node
	// Proxy is proxyd's view of its service listeners; nil when proxyd has
	// never written a status file on this node.
	Proxy *ProxyListeners `json:"proxy,omitempty"`
	// Resolvers is each managed container's effective resolver order;
	// nil when it could not be read.
	Resolvers *ResolverReport `json:"resolvers,omitempty"`
}

// ResolverReport says whether managed containers can resolve svc.local. A
// container's first nameserver must be the node's svc.local resolver: Go and
// glibc clients stop at the first definitive answer, and rootless nerdctl
// lists rootlesskit's own resolver first unless the agent moves ours ahead.
type ResolverReport struct {
	Expected   string              `json:"expected,omitempty"` // the node's svc.local resolver; empty when none is configured
	Port       uint32              `json:"port,omitempty"`
	Problem    string              `json:"problem,omitempty"` // a node-level reason no container can resolve svc.local
	Containers []ContainerResolver `json:"containers"`
}

// ContainerResolver is one container's resolver setup and whether it works.
type ContainerResolver struct {
	Container   string   `json:"container"`
	Nameservers []string `json:"nameservers"`
	Search      []string `json:"search,omitempty"`
	OK          bool     `json:"ok"`
	Problem     string   `json:"problem,omitempty"`
}

// AnalyzeResolvers checks each container's resolver order against the node's
// svc.local resolver (expected, listening on port).
func AnalyzeResolvers(expected string, port uint32, containers []nerdctl.ContainerResolver) *ResolverReport {
	r := &ResolverReport{Expected: expected, Port: port, Containers: []ContainerResolver{}}
	switch {
	case expected == "":
		r.Problem = "this node injects no DNS, so containers cannot resolve svc.local; start the orchestrator with --dns-addr (see docs/production.md)"
	case port != 53:
		r.Problem = fmt.Sprintf("the svc.local resolver listens on port %d, which a container's resolv.conf cannot express, so Go and glibc programs cannot use it; svc.local works only through the mesh gateway on port 53 (enable the mesh with the container backend)", port)
	}
	for _, c := range containers {
		cr := ContainerResolver{Container: c.Container, Nameservers: c.Nameservers, Search: c.Search}
		switch {
		case r.Problem != "":
			cr.Problem = "no usable svc.local resolver on this node"
		case len(c.Nameservers) == 0 || c.Nameservers[0] != expected:
			first := "none"
			if len(c.Nameservers) > 0 {
				first = c.Nameservers[0]
			}
			cr.Problem = fmt.Sprintf("first nameserver is %s, consulted before the svc.local resolver %s: Go and glibc programs get \"no such host\" for svc.local names. The node repairs this on its next poll; if it persists, recreate the container", first, expected)
		default:
			cr.OK = true
		}
		r.Containers = append(r.Containers, cr)
	}
	return r
}

// ProxyListeners is proxyd's listener status plus whether it is still fresh.
type ProxyListeners struct {
	proxycfg.ListenerStatus
	Stale bool   `json:"stale"`           // proxyd has not refreshed the file recently: it is probably not running
	Error string `json:"error,omitempty"` // the status file exists but could not be read
}

// ReadProxyListeners loads proxyd's status from dataDir, or returns nil if
// proxyd has never written one.
func ReadProxyListeners(dataDir string, now time.Time) *ProxyListeners {
	st, err := proxycfg.ReadListenerStatus(proxycfg.StatusPathFor(dataDir))
	if err != nil {
		return &ProxyListeners{Error: err.Error()}
	}
	if st == nil {
		return nil
	}
	return &ProxyListeners{ListenerStatus: *st, Stale: st.Stale(now)}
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
