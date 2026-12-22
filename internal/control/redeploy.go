package control

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/pkg/types"
)

// RedeployKeepingData replaces the workload named like next when that one has
// volumes. Redeploying by removing and submitting again could start it on
// another node with empty volumes, so its record is updated where it is.
//
// handled is false when there is no such workload or it keeps no data on a
// node; the caller then replaces it as it sees fit. next supplies the kind and
// spec only.
func (s *Server) RedeployKeepingData(ctx context.Context, next types.Workload) (resp *gen.SubmitResponse, handled bool, err error) {
	if err := s.requireLeader(); err != nil {
		return nil, true, err
	}
	if err := s.CheckNameNotOwned(next.Name()); err != nil {
		return nil, true, err
	}
	var old types.Workload
	found := false
	for _, wl := range s.peer.State().Workloads {
		if wl.GroupName == "" && wl.Name() == next.Name() {
			old, found = wl, true
			break
		}
	}
	// A replica parent is never assigned a node; its children hold the data.
	if !found || !hasVolumes(old) || (replicas(old) == 1 && old.NodeID == "") {
		return nil, false, nil
	}
	resp, err = s.replaceInPlace(ctx, old, next, replaceOptions{})
	return resp, true, err
}

// replaceOptions says how replaceInPlace treats the old workload.
type replaceOptions struct {
	// update is an explicit stack update: anonymous volumes are kept when the old
	// containers are removed, and a failed update restores the old definition.
	update bool
}

// replaceInPlace stores next's spec under old's ID, on old's node, and
// recreates its containers there. Named volumes survive; the ID, and so the
// secrets, service targets and ingress rules that name the workload, do too.
func (s *Server) replaceInPlace(ctx context.Context, old, next types.Workload, opts replaceOptions) (*gen.SubmitResponse, error) {
	prefix := "%q has volumes: "
	if opts.update {
		prefix = "cannot update %q: "
	}
	refuse := func(format string, args ...any) (*gen.SubmitResponse, error) {
		return nil, status.Errorf(codes.FailedPrecondition, prefix+format, append([]any{old.Name()}, args...)...)
	}
	switch {
	case old.Phase == types.PhaseRemoving:
		return refuse("it is being removed; try again once it is gone")
	case old.Kind != next.Kind:
		return refuse("changing between a container and a stack would leave its data behind; remove it first")
	case (replicas(old) == 1) != (replicas(next) == 1):
		return refuse("changing between one instance and several would leave its data behind; remove it first")
	}

	updated := old
	if next.Container != nil {
		spec := *next.Container
		if err := spec.RestartPolicy.Validate(); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if spec.Namespace == "" {
			spec.Namespace = "orchestrator"
		}
		updated.Container = &spec
	}
	if next.Stack != nil {
		spec := *next.Stack
		updated.Stack = &spec
	}
	if err := checkSubmittedPorts(updated); err != nil {
		return nil, err
	}
	if err := checkResources(updated); err != nil {
		return nil, err
	}
	if err := s.checkSubmittedSecrets(updated); err != nil {
		return nil, err
	}

	if replicas(old) > 1 {
		// The reconciler rolls the replicas, each on its own node.
		updated.Phase = types.PhasePending
		updated.Rollout++
		if _, err := s.writeRedeploy(updated); err != nil {
			return nil, err
		}
		return &gen.SubmitResponse{WorkloadId: old.ID, Accepted: true}, nil
	}

	node, ok := s.peer.State().Nodes[old.NodeID]
	if !ok || (node.Status != types.NodeHealthy && node.Status != types.NodeDraining) {
		return refuse("its node %q is not available; bring it back, or remove the workload first to start without the data", old.NodeID)
	}
	if err := s.roomOnNode(old, updated); err != nil {
		return refuse("%v; nothing was stopped", err)
	}
	// Written before anything is stopped, so a change made meanwhile is
	// refused here and the old containers keep running.
	updated.Phase = types.PhaseScheduled
	updated.ScheduledAt = time.Now()
	updated.PortAllocations = nil // reassigned for the new spec's ports
	committed, err := s.writeRedeploy(updated)
	if err != nil {
		return nil, err
	}
	// Redeploy recreates the containers even if the spec is unchanged. Named
	// volumes survive.
	toStop := committed
	if opts.update {
		// The new containers do not reuse the old ones' anonymous volumes, but
		// deleting data as a side effect of a manifest edit is worse than leaving
		// them for nerdctl volume ls.
		toStop.KeepVolumes = true
	}
	if err := s.removeFromNode(ctx, node.Address, node.TLSCert, toStop); err != nil {
		slog.Warn("control: redeploy could not stop the old containers", "workload", old.ID, "node", old.NodeID, "err", err)
		if opts.update {
			// Nothing was stopped, so the old definition can simply stay.
			if s.restoreDefinition(old, old.Phase) {
				return &gen.SubmitResponse{WorkloadId: old.ID, RolledBack: true,
					Reason: "stop previous containers: " + err.Error() + "; the previous definition is unchanged"}, nil
			}
		}
		committed.Phase = types.PhaseFailed
		_, _ = s.peer.UpdateWorkload(committed) // the reconciler retries
		return &gen.SubmitResponse{WorkloadId: old.ID, Reason: "stop previous containers: " + err.Error()}, nil
	}
	resp, err := s.placeStored(ctx, committed, node.Address, node.TLSCert)
	if opts.update && err == nil && !resp.Accepted {
		return s.rollBackUpdate(ctx, old, node, resp), nil
	}
	return resp, err
}

// restoreDefinition writes old's spec back over the stored workload, keeping
// whatever else changed since, and reports whether it did.
func (s *Server) restoreDefinition(old types.Workload, phase types.WorkloadPhase) bool {
	cur, ok := s.peer.State().Workloads[old.ID]
	if !ok {
		return false
	}
	cur.Container, cur.Stack = old.Container, old.Stack
	cur.PortAllocations = nil
	cur.Phase, cur.ScheduledAt = phase, old.ScheduledAt
	if _, err := s.peer.UpdateWorkload(cur); err != nil {
		slog.Warn("control: could not restore the previous definition", "workload", old.ID, "err", err)
		return false
	}
	return true
}

// rollBackUpdate starts old's definition again after the new one failed to
// start, and says what happened in the response.
func (s *Server) rollBackUpdate(ctx context.Context, old types.Workload, node types.Node, failed *gen.SubmitResponse) *gen.SubmitResponse {
	out := &gen.SubmitResponse{WorkloadId: old.ID, Reason: "update failed: " + failed.Reason}
	if !s.restoreDefinition(old, types.PhaseScheduled) {
		out.Reason += "; the previous definition could not be restored, the cluster keeps retrying the new one"
		return out
	}
	restored := s.peer.State().Workloads[old.ID]
	back, err := s.placeStored(ctx, restored, node.Address, node.TLSCert)
	switch {
	case err != nil:
		out.Reason += "; rolling back failed: " + err.Error()
	case !back.Accepted:
		out.Reason += "; rolling back to the previous definition also failed: " + back.Reason + ". The cluster keeps retrying the previous definition"
	default:
		out.RolledBack = true
		out.Reason += "; rolled back to the previous definition, which is running again"
	}
	return out
}

// nameFree checks wl's names against other workloads. submitMu must be held.
func (s *Server) nameFree(wl types.Workload) error {
	if err := meshidx.NameConflict(s.peer.State(), wl); err != nil {
		return status.Error(codes.AlreadyExists, err.Error())
	}
	return nil
}

// writeRedeploy stores a changed spec under the same ID, checking its names
// against other workloads as a submission does.
func (s *Server) writeRedeploy(wl types.Workload) (types.Workload, error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if err := s.nameFree(wl); err != nil {
		return wl, err
	}
	committed, err := s.peer.UpdateWorkload(wl)
	if err != nil {
		return wl, raftStatus(err, "apply workload: %v", err)
	}
	return committed, nil
}
