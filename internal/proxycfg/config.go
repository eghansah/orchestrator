package proxycfg

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/eghansah/orchestrator/internal/meshidx"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Entry describes one service endpoint — the data proxyd needs to serve DNS
// and (for local entries) bind a TCP listener.
type Entry struct {
	ServiceName   string   `json:"service_name"`
	SystemPort    uint32   `json:"system_port"`
	AllocatedPort uint32   `json:"allocated_port"` // loopback port nerdctl bound
	NodeID        string   `json:"node_id"`
	NodeDataIP    string   `json:"node_data_ip"`
	ContainerPort uint32   `json:"container_port"` // port the container listens on; paired with MeshIPs
	MeshIPs       []string `json:"mesh_ips,omitempty"`
}

// MeshEntry maps a workload name (or replica group name) to the mesh IPs of
// all its live container instances across all nodes.
//
// This is an alias for meshidx.MeshEntry — the type now lives in internal/meshidx
// so ingresscfg can share it without introducing a proxycfg<->ingresscfg coupling.
// Kept here so existing callers (e.g. cmd/proxyd/main.go's proxycfg.MeshEntry
// usage) keep compiling unchanged.
type MeshEntry = meshidx.MeshEntry

// Config is the full contents of <dataDir>/proxy/config.json.
type Config struct {
	LocalNodeID string      `json:"local_node_id"`
	DataIP      string      `json:"data_ip"`
	DNSAddr     string      `json:"dns_addr"`
	Entries     []Entry     `json:"entries"`
	MeshEntries []MeshEntry `json:"mesh_entries,omitempty"`
	// DNSUpstream is set only by the in-netns resolver, which forwards public
	// names to the host proxyd rather than an inaccessible host loopback stub.
	DNSUpstream string `json:"-"`
}

// parseFQDN extracts the workload name from a container FQDN.
// "ecouniversal" → "ecouniversal"; "backend.myapp" → "myapp"
func parseFQDN(fqdn string) string {
	if i := strings.LastIndex(fqdn, "."); i >= 0 {
		return fqdn[i+1:]
	}
	return fqdn
}

// BuildMeshEntries aggregates mesh IPs for each workload (or replica group) from
// all nodes' actual state. The returned slice is ready to write into Config.MeshEntries.
//
// Delegates to meshidx.BuildMeshEntries; kept here for backward compatibility
// with existing callers.
func BuildMeshEntries(allStates map[string]types.ActualWorkloadState, raftState internraft.ClusterState) []MeshEntry {
	return meshidx.BuildMeshEntries(allStates, raftState)
}

// Write atomically rewrites <dataDir>/proxy/config.json from current cluster state.
// Entries are generated for both TCP Services and IngressRules (which have their own SystemPort).
// Entries whose workload is unscheduled (NodeID == "") are omitted.
func Write(dataDir, localNodeID, dataIP, dnsAddr string, state internraft.ClusterState) error {
	return WriteWithMesh(dataDir, localNodeID, dataIP, dnsAddr, state, nil)
}

// WriteWithMesh is like Write but also includes mesh DNS entries.
func WriteWithMesh(dataDir, localNodeID, dataIP, dnsAddr string, state internraft.ClusterState, meshEntries []MeshEntry) error {
	cfg := Config{
		LocalNodeID: localNodeID,
		DataIP:      dataIP,
		DNSAddr:     dnsAddr,
		MeshEntries: meshEntries,
	}

	// name (workload or replica-group) → mesh IPs, built once for this write.
	meshByName := make(map[string][]string, len(meshEntries))
	for _, me := range meshEntries {
		meshByName[me.Name] = me.MeshIPs
	}

	for _, svc := range state.Services {
		wlName := parseFQDN(svc.ContainerFQDN)
		wl, ok := findWorkload(state, wlName)
		if !ok {
			slog.Warn("proxycfg: skipping service — workload not found",
				"service", svc.Name, "fqdn", svc.ContainerFQDN, "resolved_name", wlName)
			continue
		}
		if wl.NodeID == "" {
			slog.Warn("proxycfg: skipping service — workload not scheduled",
				"service", svc.Name, "workload", wlName)
			continue
		}
		node, ok := state.Nodes[wl.NodeID]
		if !ok {
			slog.Warn("proxycfg: skipping service — node not found",
				"service", svc.Name, "node_id", wl.NodeID)
			continue
		}
		allocPort := allocatedPortFor(wl.PortAllocations, svc.ContainerPort)
		if allocPort == 0 {
			slog.Warn("proxycfg: skipping service — no allocated port for container port",
				"service", svc.Name, "container_port", svc.ContainerPort)
			continue
		}
		slog.Info("proxycfg: writing service entry",
			"service", svc.Name, "system_port", svc.SystemPort,
			"container_port", svc.ContainerPort, "allocated_port", allocPort,
			"node", wl.NodeID, "node_ip", node.DataIP)
		cfg.Entries = append(cfg.Entries, Entry{
			ServiceName:   svc.Name,
			SystemPort:    svc.SystemPort,
			AllocatedPort: allocPort,
			NodeID:        wl.NodeID,
			NodeDataIP:    node.DataIP,
			ContainerPort: svc.ContainerPort,
			MeshIPs:       meshByName[meshidx.GroupNameForWorkload(wl)],
		})
	}

	for _, rule := range state.IngressRules {
		if rule.SystemPort == 0 {
			slog.Warn("proxycfg: skipping ingress rule — no system port assigned", "rule_id", rule.ID)
			continue
		}
		wlName := parseFQDN(rule.ContainerFQDN)
		wl, ok := findWorkload(state, wlName)
		if !ok {
			slog.Warn("proxycfg: skipping ingress rule — workload not found",
				"rule_id", rule.ID, "fqdn", rule.ContainerFQDN, "resolved_name", wlName)
			continue
		}
		if wl.NodeID == "" {
			slog.Warn("proxycfg: skipping ingress rule — workload not scheduled",
				"rule_id", rule.ID, "workload", wlName)
			continue
		}
		node, ok := state.Nodes[wl.NodeID]
		if !ok {
			slog.Warn("proxycfg: skipping ingress rule — node not found",
				"rule_id", rule.ID, "node_id", wl.NodeID)
			continue
		}
		allocPort := allocatedPortFor(wl.PortAllocations, rule.ContainerPort)
		if allocPort == 0 {
			slog.Warn("proxycfg: skipping ingress rule — no allocated port for container port",
				"rule_id", rule.ID, "container_port", rule.ContainerPort)
			continue
		}
		// A named rule resolves at <name>.svc.local, the same as a TCP Service;
		// unnamed rules fall back to the rule ID so they still get a (unusable
		// but harmless) table entry, preserving pre-Name behavior.
		dnsName := rule.ID
		if rule.Name != "" {
			dnsName = rule.Name
		}
		slog.Info("proxycfg: writing ingress entry",
			"rule_id", rule.ID, "name", rule.Name, "system_port", rule.SystemPort,
			"container_port", rule.ContainerPort, "allocated_port", allocPort,
			"node", wl.NodeID, "node_ip", node.DataIP)
		cfg.Entries = append(cfg.Entries, Entry{
			ServiceName:   dnsName,
			SystemPort:    rule.SystemPort,
			AllocatedPort: allocPort,
			NodeID:        wl.NodeID,
			NodeDataIP:    node.DataIP,
			ContainerPort: rule.ContainerPort,
			MeshIPs:       meshByName[meshidx.GroupNameForWorkload(wl)],
		})
	}

	dir := filepath.Join(dataDir, "proxy")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	dst := filepath.Join(dir, "config.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ConfigPath returns the canonical path for the config file.
func ConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "proxy", "config.json")
}

func findWorkload(state internraft.ClusterState, name string) (types.Workload, bool) {
	for _, wl := range state.Workloads {
		if wl.Name() == name {
			return wl, true
		}
	}
	return types.Workload{}, false
}

func allocatedPortFor(pas []types.PortAllocation, targetPort uint32) uint32 {
	for _, pa := range pas {
		if pa.ContainerPort == targetPort {
			return pa.AllocatedPort
		}
	}
	return 0
}
