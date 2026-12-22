package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/internal/meshidx"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

type headlessTargetJSON struct {
	WorkloadKind   string `json:"workload_kind"` // "container" | "stack"
	WorkloadName   string `json:"workload_name"`
	WorkloadID     string `json:"workload_id,omitempty"` // legacy binding only; ignored when workload_name is set
	Selection      string `json:"selection"`             // "group" | "replica"
	ReplicaIndex   int    `json:"replica_index"`
	ComposeService string `json:"compose_service,omitempty"`
	Ordinal        int    `json:"ordinal,omitempty"`
}

func (t headlessTargetJSON) toTarget() types.HeadlessTarget {
	return types.HeadlessTarget{WorkloadKind: workloadKind(t.WorkloadKind), WorkloadName: t.WorkloadName, WorkloadID: t.WorkloadID,
		Selection: types.HeadlessSelection(t.Selection), ReplicaIndex: t.ReplicaIndex, ComposeService: t.ComposeService, Ordinal: t.Ordinal}
}

func targetJSON(t types.HeadlessTarget) headlessTargetJSON {
	return headlessTargetJSON{WorkloadKind: kindString(t.WorkloadKind), WorkloadName: t.WorkloadName, WorkloadID: t.WorkloadID,
		Selection: string(t.Selection), ReplicaIndex: t.ReplicaIndex, ComposeService: t.ComposeService, Ordinal: t.Ordinal}
}

func workloadKind(s string) types.WorkloadKind {
	if s == "stack" {
		return types.KindStack
	}
	return types.KindContainer
}

type headlessEndpointJSON struct {
	IP        string `json:"ip"`
	NodeID    string `json:"node_id"`
	Container string `json:"container"`
	Status    string `json:"status"`
}

// headlessResolution is the live view of a target: its endpoints, whether it
// is available, and if not, why.
type headlessResolution struct {
	TargetLabel string                 `json:"target_label"`
	Endpoints   []headlessEndpointJSON `json:"endpoints"`
	Status      string                 `json:"status"` // "available" | "unavailable"
	Reason      string                 `json:"reason,omitempty"`
}

type headlessServiceJSON struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	DNSName       string             `json:"dns_name"`
	ContainerPort uint32             `json:"container_port"`
	Target        headlessTargetJSON `json:"target"`
	CreatedAt     int64              `json:"created_at"`
	UpdatedAt     int64              `json:"updated_at"`
	headlessResolution
}

// resolveHeadless describes and resolves a target against current state,
// with the same eligibility rules DNS uses.
func (s *Server) resolveHeadless(state internraft.ClusterState, instances []meshidx.Instance, t types.HeadlessTarget) headlessResolution {
	res := headlessResolution{TargetLabel: targetLabel(state, t), Endpoints: []headlessEndpointJSON{}, Status: "unavailable"}
	for _, inst := range meshidx.ResolveTarget(state, t, instances) {
		res.Endpoints = append(res.Endpoints, headlessEndpointJSON{IP: inst.IP, NodeID: inst.NodeID, Container: inst.Container.Name, Status: inst.Container.Status})
	}
	if len(res.Endpoints) > 0 {
		res.Status = "available"
	} else {
		res.Reason = meshidx.ExplainUnavailable(s.ctrl.ActualStates(), state, t, time.Now())
	}
	return res
}

func targetLabel(state internraft.ClusterState, t types.HeadlessTarget) string {
	wl, _, bound := meshidx.TargetWorkload(state, t)
	name := t.WorkloadName
	switch {
	case bound:
		name = wl.Name()
	case name == "":
		name = "removed workload " + t.WorkloadID
	}
	// Unbound targets have no replica count to consult; show a stored index.
	if t.Selection == types.HeadlessReplica && (wl.ReplicaCount() > 1 || (!bound && t.ReplicaIndex > 0)) {
		name = fmt.Sprintf("%s-%d", name, t.ReplicaIndex)
	}
	if t.ComposeService != "" {
		name = fmt.Sprintf("%s / %s", name, t.ComposeService)
		if t.Selection == types.HeadlessReplica {
			name = fmt.Sprintf("%s #%d", name, t.Ordinal)
		}
	}
	return name
}

func (s *Server) headlessInstances(state internraft.ClusterState) []meshidx.Instance {
	return meshidx.EligibleInstances(s.ctrl.ActualStates(), state, time.Now())
}

func (s *Server) handleListHeadless(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	instances := s.headlessInstances(state)
	out := make([]headlessServiceJSON, 0, len(state.HeadlessServices))
	for _, hs := range state.HeadlessServices {
		out = append(out, headlessServiceJSON{
			ID: hs.ID, Name: hs.Name, DNSName: strings.ToLower(hs.Name) + ".mesh", ContainerPort: hs.ContainerPort,
			Target: targetJSON(hs.Target), CreatedAt: hs.CreatedAt.Unix(), UpdatedAt: hs.UpdatedAt.Unix(),
			headlessResolution: s.resolveHeadless(state, instances, hs.Target),
		})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	writeJSON(w, out)
}

type headlessRequest struct {
	Name          string             `json:"name"`
	ContainerPort uint32             `json:"container_port"`
	Target        headlessTargetJSON `json:"target"`
}

func (s *Server) saveHeadless(w http.ResponseWriter, r *http.Request, id string) {
	var req headlessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	saved, err := s.ctrl.ApplyHeadlessService(types.HeadlessService{ID: id, Name: req.Name, ContainerPort: req.ContainerPort, Target: req.Target.toTarget()})
	if err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, map[string]any{"id": saved.ID, "name": saved.Name, "dns_name": strings.ToLower(saved.Name) + ".mesh"})
}

func (s *Server) handleCreateHeadless(w http.ResponseWriter, r *http.Request) {
	s.saveHeadless(w, r, "")
}

func (s *Server) handleUpdateHeadless(w http.ResponseWriter, r *http.Request) {
	s.saveHeadless(w, r, r.PathValue("id"))
}

func (s *Server) handleDeleteHeadless(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.RemoveHeadlessService(r.PathValue("id")); err != nil {
		st, _ := status.FromError(err)
		writeError(w, grpcHTTPStatus(st.Code()), st.Message())
		return
	}
	writeJSON(w, map[string]any{"deleted": true})
}

// handlePreviewHeadless resolves an unsaved target so the form can show its
// endpoints and connection address before saving.
func (s *Server) handlePreviewHeadless(w http.ResponseWriter, r *http.Request) {
	var req headlessRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	state := s.peer.State()
	target := meshidx.BindByName(state, req.Target.toTarget()) // as saving does
	res := s.resolveHeadless(state, s.headlessInstances(state), target)
	out := map[string]any{"resolution": res}
	if req.Name != "" {
		out["connection"] = fmt.Sprintf("%s.mesh:%d", strings.ToLower(req.Name), req.ContainerPort)
		if err := meshidx.ValidateHeadless(state, types.HeadlessService{ID: r.URL.Query().Get("id"), Name: req.Name,
			ContainerPort: req.ContainerPort, Target: target}); err != nil {
			out["error"] = err.Error()
		}
	}
	writeJSON(w, out)
}

type headlessReplicaJSON struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	NodeID string `json:"node_id"`
	Phase  string `json:"phase"`
}

type headlessWorkloadJSON struct {
	WorkloadID      string                `json:"workload_id"`
	Name            string                `json:"name"`
	Kind            string                `json:"kind"` // "container" | "stack"
	Replicas        []headlessReplicaJSON `json:"replicas"`
	ComposeServices []string              `json:"compose_services,omitempty"`
}

// handleHeadlessTargets lists the logical workloads a headless service can
// target: top-level workloads only (replica groups by their parent), each
// with its logical replicas and, for stacks, the services in its compose file.
func (s *Server) handleHeadlessTargets(w http.ResponseWriter, _ *http.Request) {
	state := s.peer.State()
	out := []headlessWorkloadJSON{}
	for _, wl := range state.Workloads {
		if wl.GroupName != "" {
			continue
		}
		t := headlessWorkloadJSON{WorkloadID: wl.ID, Name: wl.Name(), Kind: kindString(wl.Kind), Replicas: []headlessReplicaJSON{}}
		if n := wl.ReplicaCount(); n > 1 {
			for i := range n {
				r := headlessReplicaJSON{Index: i, Name: fmt.Sprintf("%s-%d", wl.Name(), i), Phase: "not created"}
				if child, ok := state.Workloads[types.ReplicaChildID(wl.ID, i)]; ok {
					r.NodeID, r.Phase = child.NodeID, child.Phase.String()
				}
				t.Replicas = append(t.Replicas, r)
			}
		} else {
			t.Replicas = append(t.Replicas, headlessReplicaJSON{Index: 0, Name: wl.Name(), NodeID: wl.NodeID, Phase: wl.Phase.String()})
		}
		if wl.Stack != nil {
			t.ComposeServices = composeServiceNames(wl.Stack.ComposeYAML)
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	writeJSON(w, out)
}

// composeServiceNames returns the sorted service names declared in a compose
// file, or nil if it cannot be parsed.
func composeServiceNames(composeYAML string) []string {
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil
	}
	names := make([]string, 0, len(doc.Services))
	for name := range doc.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// importHeadless applies bundle aliases; targets are bound by workload kind
// and name, which must already be deployed (workloads import first).
func (s *Server) importHeadless(entries []export.HeadlessEntry, overwrite bool, report *importReport) {
	for _, e := range entries {
		state := s.peer.State()
		var existing *types.HeadlessService
		for _, hs := range state.HeadlessServices {
			if strings.EqualFold(hs.Name, e.Name) {
				hs := hs
				existing = &hs
			}
		}
		if existing != nil && !overwrite {
			report.Skipped = append(report.Skipped, "headless service "+e.Name+" already exists")
			continue
		}
		hs := types.HeadlessService{Name: e.Name, ContainerPort: e.ContainerPort, Target: types.HeadlessTarget{
			WorkloadKind: workloadKind(e.WorkloadKind), WorkloadName: e.WorkloadName,
			Selection: types.HeadlessSelection(e.Selection), ReplicaIndex: e.ReplicaIndex,
			ComposeService: e.ComposeService, Ordinal: e.Ordinal,
		}}
		if existing != nil {
			hs.ID = existing.ID
		}
		if _, err := s.ctrl.ApplyHeadlessService(hs); err != nil {
			st, _ := status.FromError(err)
			report.Errors = append(report.Errors, "headless service "+e.Name+": "+st.Message())
			continue
		}
		report.Imported["headless_services"]++
	}
}
