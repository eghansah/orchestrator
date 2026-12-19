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
	refuse := func(format string, args ...any) (*gen.SubmitResponse, bool, error) {
		return nil, true, status.Errorf(codes.FailedPrecondition, "%q has volumes: "+format, append([]any{old.Name()}, args...)...)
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
			return nil, true, status.Error(codes.InvalidArgument, err.Error())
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
		return nil, true, err
	}
	if err := s.checkSubmittedSecrets(updated); err != nil {
		return nil, true, err
	}

	if replicas(old) > 1 {
		// The reconciler rolls the replicas, each on its own node.
		updated.Phase = types.PhasePending
		updated.Rollout++
		if _, err := s.writeRedeploy(updated); err != nil {
			return nil, true, err
		}
		return &gen.SubmitResponse{WorkloadId: old.ID, Accepted: true}, true, nil
	}

	node, ok := s.peer.State().Nodes[old.NodeID]
	if !ok || (node.Status != types.NodeHealthy && node.Status != types.NodeDraining) {
		return refuse("its node %q is not available; bring it back, or remove the workload first to start without the data", old.NodeID)
	}
	// Written before anything is stopped, so a change made meanwhile is
	// refused here and the old containers keep running.
	updated.Phase = types.PhaseScheduled
	updated.ScheduledAt = time.Now()
	updated.PortAllocations = nil // reassigned for the new spec's ports
	committed, err := s.writeRedeploy(updated)
	if err != nil {
		return nil, true, err
	}
	// Redeploy recreates the containers even if the spec is unchanged. Named
	// volumes survive.
	if err := s.removeFromNode(ctx, node.Address, node.TLSCert, committed); err != nil {
		slog.Warn("control: redeploy could not stop the old containers", "workload", old.ID, "node", old.NodeID, "err", err)
		committed.Phase = types.PhaseFailed
		_, _ = s.peer.UpdateWorkload(committed) // the reconciler retries
		return &gen.SubmitResponse{WorkloadId: old.ID, Reason: "stop previous containers: " + err.Error()}, true, nil
	}
	resp, err = s.placeStored(ctx, committed, node.Address, node.TLSCert)
	return resp, true, err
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
