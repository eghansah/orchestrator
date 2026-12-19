package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"sort"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/meshd"
)

// meshHostConflicts is replaced in tests, which cannot control this machine's networks.
var meshHostConflicts = meshcidr.HostConflicts

// meshMoveJSON is one node's mesh subnet, and where a change would put it.
type meshMoveJSON struct {
	ID        string `json:"id"`
	Subnet    string `json:"subnet,omitempty"`
	Addr      string `json:"addr,omitempty"`
	NewSubnet string `json:"new_subnet,omitempty"`
	NewAddr   string `json:"new_addr,omitempty"`
	Self      bool   `json:"self,omitempty"` // the node answering this request
}

// meshCIDRJSON describes the cluster's mesh range, and a change to it.
type meshCIDRJSON struct {
	CIDR      string         `json:"cidr"`
	Default   string         `json:"default"`
	Capacity  int            `json:"capacity"`            // nodes the current range can hold
	Requested string         `json:"requested,omitempty"` // the range asked for
	Changed   bool           `json:"changed,omitempty"`   // the range was changed by this request
	DryRun    bool           `json:"dry_run,omitempty"`
	Nodes     []meshMoveJSON `json:"nodes"`
}

func meshCapacity(cidr string) int {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || p.Bits() > 24 {
		return 0
	}
	return 1 << (24 - p.Bits())
}

// handleGetMeshCIDR returns the cluster's mesh range and each node's subnet.
func (s *Server) handleGetMeshCIDR(w http.ResponseWriter, _ *http.Request) {
	st := s.peer.State()
	cidr := st.MeshCIDR
	if cidr == "" {
		cidr = meshcidr.Legacy
	}
	out := meshCIDRJSON{CIDR: cidr, Default: meshcidr.Default, Capacity: meshCapacity(cidr), Nodes: []meshMoveJSON{}}
	for id, n := range st.Nodes {
		if n.MeshSubnet == "" {
			continue
		}
		out.Nodes = append(out.Nodes, meshMoveJSON{ID: id, Subnet: n.MeshSubnet, Addr: n.MeshAddr, Self: id == s.peer.NodeID()})
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
	writeJSON(w, out)
}

// handleSetMeshCIDR moves the cluster onto a new mesh range. With dry_run it
// only reports what would move.
//
// Every node with a mesh subnet is given a new one at once, and each node then
// rebuilds its own mesh network: workloads attached to it are removed and
// placed again, so they get addresses in the new range. The request is refused
// when the range overlaps this node's networks, cannot hold every node, or a
// node has not been upgraded. Other nodes' networks are checked by those
// nodes: one whose own networks overlap keeps its current mesh network and
// says so (see ctl mesh status).
func (s *Server) handleSetMeshCIDR(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CIDR   string `json:"cidr"`
		DryRun bool   `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	prefix, err := meshcidr.Parse(req.CIDR)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	canonical := prefix.String()
	st := s.peer.State()
	current := st.MeshCIDR
	if current == "" {
		current = meshcidr.Legacy
	}
	self := s.peer.NodeID()

	out := meshCIDRJSON{CIDR: current, Default: meshcidr.Default, Capacity: meshCapacity(current), Requested: canonical, DryRun: req.DryRun, Nodes: []meshMoveJSON{}}
	if canonical == current {
		for id, n := range st.Nodes {
			if n.MeshSubnet != "" {
				out.Nodes = append(out.Nodes, meshMoveJSON{ID: id, Subnet: n.MeshSubnet, Addr: n.MeshAddr, Self: id == self})
			}
		}
		sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
		writeJSON(w, out) // already there: nothing to do
		return
	}

	_, moved, err := s.peer.PlanMeshCIDR(canonical)
	if err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	for id, n := range moved {
		out.Nodes = append(out.Nodes, meshMoveJSON{
			ID: id, Subnet: st.Nodes[id].MeshSubnet, Addr: st.Nodes[id].MeshAddr,
			NewSubnet: n.MeshSubnet, NewAddr: n.MeshAddr, Self: id == self,
		})
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })

	if conflicts := meshHostConflicts(prefix); len(conflicts) > 0 {
		writeError(w, http.StatusConflict, meshcidr.Describe(prefix, conflicts))
		return
	}
	if req.DryRun {
		writeJSON(w, out)
		return
	}
	if !s.peer.IsLeader() {
		writeError(w, http.StatusConflict, fmt.Sprintf("this node is not the leader; run this against the leader (%s)", s.peer.LeaderID()))
		return
	}
	if _, err := s.peer.SetMeshCIDR(canonical); err != nil {
		writeError(w, raftHTTPStatus(err), err.Error())
		return
	}
	out.Changed = true
	writeJSON(w, out)
}

// handleMeshStatus returns this node's own view of its mesh: its subnet and
// whether its mesh network matches it. Each node knows only its own, so a
// cluster-wide change is followed by asking each node.
func (s *Server) handleMeshStatus(w http.ResponseWriter, _ *http.Request) {
	var st *meshd.Status
	if s.agent != nil {
		st = s.agent.MeshStatus()
	}
	if st == nil {
		st = &meshd.Status{Enabled: false}
	}
	writeJSON(w, struct {
		Node string `json:"node"`
		*meshd.Status
	}{s.peer.NodeID(), st})
}
