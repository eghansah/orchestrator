package control

import (
	"context"
	"log/slog"
	"maps"
	"time"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// onDrainingNode reports whether wl is to be moved off its node because an
// operator drained it. A node that has stopped reporting is handled by
// nodeGone instead: nothing can be stopped there.
func onDrainingNode(state internraft.ClusterState, actual map[string]types.ActualWorkloadState, wl types.Workload) bool {
	if wl.NodeID == "" || wl.Phase == types.PhaseStopped || wl.Phase == types.PhaseRemoving {
		return false
	}
	if state.Nodes[wl.NodeID].Status != types.NodeDraining {
		return false
	}
	st, ok := actual[wl.NodeID]
	return ok && time.Since(st.ReportedAt) <= staleReportAge
}

// drain moves wl off its draining node and reports whether it did. The old
// containers are stopped before new ones are started, so two copies never run.
// Where wl cannot move, it is left as it is and the reason is kept for
// InspectWorkload.
func (r *Reconciler) drain(ctx context.Context, wl types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) bool {
	stay := func(reason string) bool {
		r.ctrl.setDrainBlock(wl.ID, reason)
		return false
	}
	if r.ctrl.placementInFlight(wl.ID) {
		return false
	}
	if ok, reason := r.mayRelocate(wl, state, actual); !ok {
		return stay(reason)
	}
	// One replica at a time, so the others keep serving.
	for _, other := range state.Workloads {
		if wl.GroupName != "" && other.GroupName == wl.GroupName && other.ID != wl.ID {
			current := r.ctrl.peer.State().Workloads[other.ID]
			if current.Phase != types.PhaseRunning || !observedHealthy(current, actual) ||
				actual[current.NodeID].ReportedAt.Before(current.PlacedAt) {
				return stay("waiting for the other replicas to be running")
			}
		}
	}
	avoid := map[string]bool{wl.NodeID: true}
	maps.Copy(avoid, siblingNodes(state, wl))
	for id := range state.Nodes {
		if lost, _ := r.nodeLost(state, actual, id); lost {
			avoid[id] = true
		}
	}
	// Nothing is stopped until there is somewhere to start it.
	if _, err := selectNode(state, wl.Reserves(), avoid, wl.ID); err != nil {
		return stay(err.Error())
	}

	old := state.Nodes[wl.NodeID]
	stopping := wl
	stopping.KeepVolumes = true
	if err := r.ctrl.removeFromNode(ctx, old.Address, old.TLSCert, stopping); err != nil {
		slog.Warn("reconciler: drain could not stop a workload", "workload", wl.ID, "node", old.ID, "err", err)
		return stay("could not stop it: " + err.Error())
	}
	slog.Info("reconciler: moving workload off drained node", "workload", wl.ID, "node", old.ID)
	r.ctrl.setDrainBlock(wl.ID, "")
	wl.NodeID = ""
	r.tryPlace(ctx, wl, avoid)
	return true
}
