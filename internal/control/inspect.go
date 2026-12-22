package control

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	nodeLogTimeout = 20 * time.Second
	// logsBudget bounds the whole reply so it fits the 4 MiB gRPC message limit.
	logsBudget = 3 << 20
)

// allStates is the latest report of every node, or none when this server has
// no agent (tests).
func (s *Server) allStates() map[string]types.ActualWorkloadState {
	if s.actualStates != nil {
		return s.actualStates()
	}
	return nil
}

// SetActualStates installs the source of what nodes report. Call before
// serving requests.
func (s *Server) SetActualStates(source func() map[string]types.ActualWorkloadState) {
	s.actualStates = source
}

// ActualStates returns the latest report of every node that has sent one.
func (s *Server) ActualStates() map[string]types.ActualWorkloadState { return s.allStates() }

// findWorkload resolves a workload ID or name. A replicated workload's
// replicas are returned after it.
func (s *Server) findWorkload(ref string) (types.Workload, []types.Workload, error) {
	if ref == "" {
		return types.Workload{}, nil, status.Error(codes.InvalidArgument, "workload is required: an ID or a name")
	}
	state := s.peer.State()
	wl, ok := state.Workloads[ref]
	if !ok {
		var matches []types.Workload
		for _, w := range state.Workloads {
			if w.Name() == ref && w.GroupName == "" {
				matches = append(matches, w)
			}
		}
		switch len(matches) {
		case 0:
			return types.Workload{}, nil, status.Errorf(codes.NotFound, "no workload %q; see ctl ps", ref)
		case 1:
			wl = matches[0]
		default:
			return types.Workload{}, nil, status.Errorf(codes.InvalidArgument, "%d workloads are named %q; use an ID", len(matches), ref)
		}
	}
	var children []types.Workload
	if isReplicaParent(wl) {
		for _, c := range replicaChildren(state, wl) {
			children = append(children, c)
		}
		slices.SortFunc(children, func(a, b types.Workload) int { return cmp.Compare(a.ID, b.ID) })
	}
	return wl, children, nil
}

// InspectWorkload explains why a workload is in the state it is in.
func (s *Server) InspectWorkload(_ context.Context, req *gen.InspectWorkloadRequest) (*gen.InspectWorkloadResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	wl, children, err := s.findWorkload(req.GetWorkload())
	if err != nil {
		return nil, err
	}
	actual := s.allStates()
	now := time.Now()
	resp := &gen.InspectWorkloadResponse{Workloads: []*gen.WorkloadInspection{s.inspectOne(wl, children, actual, now)}}
	for _, c := range children {
		resp.Workloads = append(resp.Workloads, s.inspectOne(c, nil, actual, now))
	}
	return resp, nil
}

func (s *Server) inspectOne(wl types.Workload, replicas []types.Workload, actual map[string]types.ActualWorkloadState, now time.Time) *gen.WorkloadInspection {
	in := &gen.WorkloadInspection{
		Id: wl.ID, Name: wl.Name(), Kind: "container", NodeId: wl.NodeID,
		Phase:     types.WorkloadToProto(wl).Phase,
		CreatedAt: wl.CreatedAt.Unix(),
	}
	if wl.Kind == types.KindStack {
		in.Kind = "stack"
	}
	if n := s.placeNote(wl.ID); n.Reason != "" {
		in.LastError, in.LastErrorAt, in.FailedAttempts = n.Reason, n.At.Unix(), n.Count
	}
	if n := s.retryNote(wl.ID); n.Reason != "" {
		in.RetryReason, in.RetryAt, in.Retries = n.Reason, n.At.Unix(), n.Count
	}

	st, reported := actual[wl.NodeID]
	if wl.NodeID != "" && reported {
		in.NodeReportedAt = st.ReportedAt.Unix()
		in.NodeReporting = now.Sub(st.ReportedAt) <= staleReportAge
	}
	if wl.NodeID != "" {
		in.Services = serviceStatuses(wl, st)
	}

	if wl.Container != nil {
		if app := wl.Container.Labels[types.LabelApp]; app != "" {
			in.App = app
			n, _ := strconv.ParseUint(wl.Container.Labels[types.LabelRelease], 10, 32)
			in.ReleaseNumber = uint32(n)
			if r, _, err := s.findRelease(app, uint32(n)); err == nil && n != 0 {
				in.ReleaseStatus, in.ReleaseError = string(r.Status), r.Error
			}
		}
	}
	if wl.Container != nil {
		in.CpuMillis, in.MemoryBytes = wl.Container.CPUMillis, wl.Container.MemoryBytes
	} else if need := wl.Reserves(); !need.IsZero() {
		in.CpuMillis, in.MemoryBytes = uint32(need.CPUMillis), need.MemoryBytes
	}
	in.DrainBlocked = s.drainBlock(wl.ID)
	in.Summary = summarize(wl, in, replicas)
	return in
}

// serviceStatuses lists the containers a node reported for wl.
func serviceStatuses(wl types.Workload, st types.ActualWorkloadState) []*gen.ServiceStatus {
	var out []*gen.ServiceStatus
	add := func(c types.ActualContainer) {
		name := c.ComposeService
		if name == "" {
			name = c.Name
		}
		out = append(out, &gen.ServiceStatus{
			Service: name, Container: c.Name, State: c.State, ExitCode: int32(c.ExitCode), Status: c.Status,
			Health: c.Health, HealthDetail: c.HealthDetail, Release: c.Release, NodeId: st.NodeID,
		})
	}
	if wl.Kind == types.KindStack {
		for _, stack := range st.Stacks {
			if stack.WorkloadID == wl.ID {
				for _, c := range stack.Services {
					add(c)
				}
			}
		}
	} else {
		for _, c := range st.Containers {
			if c.WorkloadID == wl.ID && c.ComposeProject == "" {
				add(c)
			}
		}
	}
	slices.SortFunc(out, func(a, b *gen.ServiceStatus) int { return cmp.Compare(a.Service, b.Service) })
	return out
}

// summarize says in one sentence why wl is not running, or "" if it is.
func summarize(wl types.Workload, in *gen.WorkloadInspection, replicas []types.Workload) string {
	if len(replicas) > 0 {
		// Set when some replica has no node with room for it.
		return in.LastError
	}
	switch wl.Phase {
	case types.PhaseRemoving:
		return "being removed"
	case types.PhaseStopped:
		return "stopped"
	case types.PhaseFailed:
		if in.LastError != "" {
			return "failed to start: " + in.LastError
		}
		return fmt.Sprintf("failed on node %q; the leader has no reason on record (it may have restarted since): read the container logs", in.NodeId)
	case types.PhasePending, types.PhaseScheduled:
		if in.LastError != "" {
			return "waiting to be placed: " + in.LastError
		}
		return "waiting to be placed"
	}
	if in.NodeId != "" && !in.NodeReporting {
		if in.NodeReportedAt == 0 {
			return fmt.Sprintf("node %q has never reported", in.NodeId)
		}
		return fmt.Sprintf("node %q has not reported since %s", in.NodeId, time.Unix(in.NodeReportedAt, 0).UTC().Format(time.RFC3339))
	}
	for _, svc := range in.Services {
		switch {
		case svc.State == types.StateExited && svc.ExitCode != 0:
			return fmt.Sprintf("%s exited with code %d%s", svc.Service, svc.ExitCode, retryTail(in))
		case svc.State == "restarting":
			return fmt.Sprintf("%s is restarting repeatedly%s", svc.Service, retryTail(in))
		case svc.Health == types.Unhealthy:
			if svc.HealthDetail != "" {
				return fmt.Sprintf("%s fails its health check: %s", svc.Service, svc.HealthDetail)
			}
			return fmt.Sprintf("%s fails its health check", svc.Service)
		}
	}
	if in.RetryReason != "" {
		return in.RetryReason + retryTail(in)
	}
	return ""
}

func retryTail(in *gen.WorkloadInspection) string {
	if in.Retries == 0 {
		return ""
	}
	return fmt.Sprintf(" (re-placed %d times)", in.Retries)
}

// GetWorkloadLogs fetches recent container output from the node(s) running a
// workload.
func (s *Server) GetWorkloadLogs(ctx context.Context, req *gen.GetWorkloadLogsRequest) (*gen.GetWorkloadLogsResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	wl, children, err := s.findWorkload(req.GetWorkload())
	if err != nil {
		return nil, err
	}
	targets := []types.Workload{wl}
	if len(children) > 0 {
		targets = children
	}
	resp := &gen.GetWorkloadLogsResponse{}
	for _, t := range targets {
		resp.Containers = append(resp.Containers, s.logsOf(ctx, t, req.GetService(), req.GetTail())...)
	}
	fitBudget(resp.Containers, logsBudget)
	return resp, nil
}

// logsOf asks the node running t for its containers' output. A problem is
// reported in the entry it concerns, so one unreachable node does not hide the others.
func (s *Server) logsOf(ctx context.Context, t types.Workload, service string, tail uint32) []*gen.ContainerLogs {
	fail := func(format string, a ...any) []*gen.ContainerLogs {
		return []*gen.ContainerLogs{{Service: service, Container: t.Name(), NodeId: t.NodeID, Error: fmt.Sprintf(format, a...)}}
	}
	if t.NodeID == "" {
		return fail("%s is not on any node yet, so it has no logs", t.Name())
	}
	node, ok := s.peer.State().Nodes[t.NodeID]
	if !ok {
		return fail("node %q is not in the cluster", t.NodeID)
	}
	conn, err := s.dialNode(node.Address, node.TLSCert)
	if err != nil {
		return fail("cannot reach node %q: %v", t.NodeID, err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, nodeLogTimeout)
	defer cancel()
	got, err := gen.NewNodeServiceClient(conn).GetContainerLogs(ctx, &gen.GetContainerLogsRequest{
		WorkloadId: t.ID, Service: service, Tail: tail,
	})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return fail("node %q runs an older version that cannot return logs; upgrade it", t.NodeID)
		}
		return fail("node %q: %v", t.NodeID, err)
	}
	var out []*gen.ContainerLogs
	for _, c := range got.Containers {
		out = append(out, &gen.ContainerLogs{
			Service: c.Service, Container: c.Container, NodeId: t.NodeID, Logs: c.Logs, Truncated: c.Truncated, Error: c.Error,
		})
	}
	if len(out) == 0 {
		return fail("node %q has no container for %s; it has not been started there, or was removed", t.NodeID, t.Name())
	}
	return out
}

// fitBudget shortens the logs so their total stays within budget bytes, giving
// each container an equal share and keeping the newest lines.
func fitBudget(logs []*gen.ContainerLogs, budget int) {
	total := 0
	for _, l := range logs {
		total += len(l.Logs)
	}
	if total <= budget || len(logs) == 0 {
		return
	}
	share := budget / len(logs)
	for _, l := range logs {
		if len(l.Logs) > share {
			l.Logs = clipNewest(l.Logs, share)
			l.Truncated = true
		}
	}
}

func clipNewest(s string, max int) string {
	s = s[len(s)-max:]
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			return s[i+1:]
		}
	}
	return s
}
