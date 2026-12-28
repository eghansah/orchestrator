package wlmtls

import (
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/internal/proxycfg"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// VIPs gives a destination name its virtual IP on this node. The answer for a
// name never changes while it is in use, so a cached DNS answer cannot come to
// mean a different destination.
type VIPs interface {
	Index(name string) (int, bool) // false when the table is full
}

// Plan is what every proxy on one node shares.
type Plan struct {
	// Destinations by virtual IP index; a SidecarConfig's VIPs are these
	// indexes within its own private subnet.
	Destinations []Destination
	// DNS records with virtual IP indexes in place of addresses.
	Entries     []proxycfg.Entry
	MeshEntries []meshidx.MeshEntry
	Problems    []string
}

// Destination is one (name, port) reached through a virtual IP.
type Destination struct {
	Name    string
	Index   int
	Port    uint32
	Servers []Server
}

type replica struct {
	wl        types.Workload
	container types.ActualContainer
	node      types.Node
}

// replicas lists the running application containers of every identity.
func replicas(state internraft.ClusterState, actual map[string]types.ActualWorkloadState, now time.Time) map[string][]replica {
	out := map[string][]replica{}
	for _, nodeID := range slices.Sorted(maps.Keys(actual)) {
		ns := actual[nodeID]
		node, ok := state.Nodes[nodeID]
		if !ok || (node.Status != types.NodeHealthy && node.Status != types.NodeDraining) ||
			ns.ReportedAt.IsZero() || now.Sub(ns.ReportedAt) > meshidx.MaxStateAge {
			continue
		}
		for _, c := range ns.Containers {
			wl, ok := state.Workloads[c.WorkloadID]
			if !ok || wl.NodeID != nodeID || wl.Phase == types.PhaseRemoving || c.ComposeProject != "" ||
				!strings.HasPrefix(strings.ToLower(c.Status), "up") {
				continue
			}
			id := Identity(wl)
			out[id] = append(out[id], replica{wl, c, node})
		}
	}
	return out
}

func allocated(wl types.Workload, port uint32) uint32 {
	for _, p := range wl.PortAllocations {
		if p.ContainerPort == port {
			return p.AllocatedPort
		}
	}
	return 0
}

// address is where a proxy on localNode reaches r's port: the mesh, then the
// same node's bridge, then the target node's published port via proxyd.
func address(r replica, localNode string, port, systemPort uint32) string {
	join := func(ip string, p uint32) string { return net.JoinHostPort(ip, strconv.FormatUint(uint64(p), 10)) }
	switch {
	case r.container.MeshIP != "":
		return join(r.container.MeshIP, port)
	case r.node.ID == localNode && r.container.MTLS != nil && r.container.MTLS.ProxyIP != "":
		return join(r.container.MTLS.ProxyIP, port)
	case systemPort != 0 && r.node.DataIP != "" && allocated(r.wl, port) != 0:
		return join(r.node.DataIP, systemPort)
	}
	return ""
}

// server is how to dial one replica. Under strict mode a destination that can
// be proxied is always dialled with TLS, whether or not its proxy has been
// seen yet. Only while migrating does the observed proxy decide, and it is
// never decided by a failed handshake.
func server(state internraft.ClusterState, r replica, addr string) Server {
	s := Server{Address: addr}
	if Unsupported(r.wl) != "" {
		return s
	}
	switch Settings(state).Mode {
	case types.MTLSStrict:
		s.TLSName = ServerName(Identity(r.wl))
	case types.MTLSPermissive, types.MTLSOff:
		// Off only reaches a proxy while replicas are still being replaced.
		if r.container.MTLS != nil && r.container.MTLS.ProxyRunning {
			s.TLSName = ServerName(Identity(r.wl))
		}
	}
	return s
}

// udpOnly reports identities whose traffic the proxy could break; their names
// keep resolving to real addresses.
func udpOnly(state internraft.ClusterState, identity string) bool {
	for _, wl := range state.Workloads {
		if Identity(wl) != identity || wl.Container == nil {
			continue
		}
		for _, p := range wl.Container.Ports {
			if strings.EqualFold(p.Protocol, "udp") {
				return true
			}
		}
	}
	return false
}

// BuildPlan computes what this node's proxies resolve and dial. base is the
// DNS table the node serves to everything else; names that the proxies can
// carry are rewritten to virtual IPs and the rest are left alone.
func BuildPlan(state internraft.ClusterState, actual map[string]types.ActualWorkloadState, localNode string, base proxycfg.Config, vips VIPs, now time.Time) Plan {
	var plan Plan
	reps := replicas(state, actual, now)

	byIP := map[string]replica{}
	for _, rs := range reps {
		for _, r := range rs {
			if r.container.MeshIP != "" {
				byIP[r.container.MeshIP] = r
			}
		}
	}

	add := func(name string, port, systemPort uint32, members []replica, dialPort uint32) (int, bool) {
		index, ok := vips.Index(name)
		if !ok {
			plan.Problems = append(plan.Problems, "no virtual IP left for "+name)
			return 0, false
		}
		d := Destination{Name: name, Index: index, Port: port}
		for _, r := range members {
			if addr := address(r, localNode, dialPort, systemPort); addr != "" {
				d.Servers = append(d.Servers, server(state, r, addr))
			}
		}
		plan.Destinations = append(plan.Destinations, d)
		return index, true
	}

	// <name>.mesh: the declared ports of whatever the name resolves to now.
	for _, e := range base.MeshEntries {
		var members []replica
		identity := ""
		mixed := false
		for _, ip := range e.MeshIPs {
			r, ok := byIP[ip]
			if !ok || (identity != "" && Identity(r.wl) != identity) {
				mixed = true
				break
			}
			identity = Identity(r.wl)
			members = append(members, r)
		}
		var ports []uint32
		if !mixed && identity != "" && !udpOnly(state, identity) {
			ports = Ports(state, identity)
		}
		if len(ports) == 0 {
			plan.MeshEntries = append(plan.MeshEntries, e)
			continue
		}
		var index int
		ok := false
		for _, p := range ports {
			index, ok = add(e.Name+".mesh", p, 0, members, p)
		}
		if ok {
			plan.MeshEntries = append(plan.MeshEntries, meshidx.MeshEntry{Name: e.Name, MeshIPs: []string{strconv.Itoa(index)}})
		}
	}

	// <name>.svc.local: the service port, onto the target's container port.
	for _, e := range base.Entries {
		var identity string
		for _, s := range state.Services {
			if strings.EqualFold(s.Name, e.ServiceName) {
				identity = serviceIdentity(state, s.ContainerFQDN)
			}
		}
		for _, r := range state.IngressRules {
			if identity == "" && r.Name != "" && strings.EqualFold(r.Name, e.ServiceName) {
				identity = serviceIdentity(state, r.ContainerFQDN)
			}
		}
		members := reps[identity]
		if identity == "" || len(members) == 0 || udpOnly(state, identity) || Unsupported(members[0].wl) != "" {
			plan.Entries = append(plan.Entries, e)
			continue
		}
		index, ok := add(e.ServiceName+".svc.local", e.SystemPort, e.SystemPort, members, e.ContainerPort)
		if ok {
			e.NodeDataIP, e.NodeDataIPs = strconv.Itoa(index), nil
			plan.Entries = append(plan.Entries, e)
		}
	}
	return plan
}

func serviceIdentity(state internraft.ClusterState, fqdn string) string {
	name := TargetName(fqdn)
	for _, wl := range state.Workloads {
		if wl.Name() == name {
			return Identity(wl)
		}
	}
	return ""
}

// ForSubnet turns the plan's virtual IP indexes into addresses in one
// replica's private subnet.
func (p Plan) ForSubnet(base proxycfg.Config, vip func(index int) string) ([]Outbound, proxycfg.Config) {
	rewrite := func(s string) string {
		if i, err := strconv.Atoi(s); err == nil {
			return vip(i)
		}
		return s
	}
	out := make([]Outbound, 0, len(p.Destinations))
	for _, d := range p.Destinations {
		out = append(out, Outbound{Name: d.Name, VIP: vip(d.Index), Port: d.Port, Servers: d.Servers})
	}
	cfg := base
	cfg.Entries, cfg.MeshEntries = nil, nil
	for _, e := range p.Entries {
		e.NodeDataIP = rewrite(e.NodeDataIP)
		cfg.Entries = append(cfg.Entries, e)
	}
	for _, e := range p.MeshEntries {
		ips := make([]string, len(e.MeshIPs))
		for i, ip := range e.MeshIPs {
			ips[i] = rewrite(ip)
		}
		cfg.MeshEntries = append(cfg.MeshEntries, meshidx.MeshEntry{Name: e.Name, MeshIPs: ips})
	}
	return out, cfg
}
