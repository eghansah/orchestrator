package control

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

const reconcileInterval = 30 * time.Second

// Reconciler watches desired state in Raft and converges actual container state
// toward it. It only acts when running on the leader node.
type Reconciler struct {
	restarts map[string]restarts // health restarts, by workload ID
	ctrl     *Server
	actual   ActualStateSource

	// nodeDeadAfter, when positive, lets a node silent for longer than this
	// count as lost, so its workloads may move (see mayRelocate). Zero, the
	// default, never infers loss from silence.
	nodeDeadAfter time.Duration
	// leaderSince is when this process last became leader. A new leader has
	// no reports yet, so silence only counts once it has watched that long.
	leaderSince time.Time
}

// ActualStateSource supplies the latest per-node actual-state reports
// (*observed.Store in production).
type ActualStateSource interface {
	AllStates() map[string]types.ActualWorkloadState
}

func NewReconciler(ctrl *Server, actual ActualStateSource) *Reconciler {
	return &Reconciler{ctrl: ctrl, actual: actual, restarts: map[string]restarts{}}
}

// WithNodeDeadAfter sets the --node-dead-after threshold (0 disables it).
func (r *Reconciler) WithNodeDeadAfter(d time.Duration) *Reconciler {
	r.nodeDeadAfter = d
	return r
}

func (r *Reconciler) Run(ctx context.Context) {
	r.reconcile(ctx)
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reconcile(ctx)
		case <-r.ctrl.reconcileKick:
			r.reconcile(ctx)
		}
	}
}

func (r *Reconciler) reconcile(ctx context.Context) {
	if !r.ctrl.peer.IsLeader() {
		r.leaderSince = time.Time{}
		return
	}
	if r.leaderSince.IsZero() {
		r.leaderSince = time.Now()
	}
	r.ctrl.purgeDueItems(ctx, time.Now())
	// Cheap no-op once every alias is name-bound.
	r.ctrl.MigrateHeadlessTargets()
	state := r.ctrl.peer.State()
	actual := r.actual.AllStates()
	r.ctrl.pruneNotes(func(id string) bool { _, ok := state.Workloads[id]; return ok })
	for id := range r.restarts {
		if _, ok := state.Workloads[id]; !ok {
			delete(r.restarts, id)
		}
	}

	// One workload leaves a drained node per cycle.
	moved := false
	for _, wl := range state.Workloads {
		// Another workload in this cycle may have removed this replica while
		// rolling its parent. Do not act on the stale snapshot entry.
		if _, exists := r.ctrl.peer.State().Workloads[wl.ID]; !exists {
			continue
		}
		if wl.Phase == types.PhaseRemoving {
			if err := r.ctrl.removeWorkloads(ctx, removalTargets(state, wl)); err != nil {
				slog.Warn("reconciler: removal retry failed", "workload", wl.ID, "err", err)
			}
			continue
		}
		if isReplicaParent(wl) {
			// A parent is a template with aggregate status; it never runs
			// itself, so it is neither placed nor checked for existence.
			r.reconcileReplicas(ctx, wl, state, actual)
			continue
		}
		if (wl.Phase == types.PhaseRunning || wl.Phase == types.PhaseScheduled) && wl.NodeID != "" {
			if lost, why := r.nodeGone(state, actual, wl.NodeID); lost {
				if ok, reason := r.mayRelocate(wl, state, actual); ok {
					slog.Warn("reconciler: workload's node is lost; moving it", "workload", wl.ID, "node", wl.NodeID, "why", why)
					r.tryPlace(ctx, wl, siblingNodes(state, wl))
				} else {
					slog.Warn("reconciler: workload's node is lost; not moving it", "workload", wl.ID, "node", wl.NodeID, "why", why, "reason", reason)
				}
				continue
			}
		}
		if onDrainingNode(state, actual, wl) {
			if !moved && r.drain(ctx, wl, state, actual) {
				moved = true
				r.ctrl.kickReconciler() // for the next one
				continue
			}
			// It stays for now, and is looked after like any other. A failed
			// one is not restarted elsewhere without being stopped here first.
			if wl.Phase == types.PhaseFailed && !hasVolumes(wl) {
				continue
			}
		} else {
			r.ctrl.setDrainBlock(wl.ID, "")
		}
		switch wl.Phase {
		case types.PhasePending, types.PhaseFailed:
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		case types.PhaseScheduled:
			r.checkScheduled(ctx, wl, state, actual)
		case types.PhaseRunning:
			r.checkRunning(ctx, wl, state, actual)
		case types.PhaseStopped:
			r.checkStopped(wl, actual)
		}
	}
}

// isReplicaParent reports whether wl is the parent template of a replica
// group rather than a leaf workload.
func isReplicaParent(wl types.Workload) bool {
	return wl.GroupName == "" && replicas(wl) > 1
}

// replicaGroupName is the GroupName carried by a parent's children.
func replicaGroupName(parent types.Workload) string {
	if name := parent.Name(); name != "" {
		return name
	}
	return parent.ID
}

// replicaChildren returns the children of parent present in state.
func replicaChildren(state internraft.ClusterState, parent types.Workload) map[string]types.Workload {
	group := replicaGroupName(parent)
	children := make(map[string]types.Workload)
	for _, wl := range state.Workloads {
		if wl.GroupName == group {
			children[wl.ID] = wl
		}
	}
	return children
}

// siblingNodes returns the nodes wl must not be placed on because another
// member of its replica group is there. It is nil for a non-replica, and for
// one whose instances can share a node; selectNode still spreads those out.
func siblingNodes(state internraft.ClusterState, wl types.Workload) map[string]bool {
	if wl.GroupName == "" || canShare(wl) {
		return nil
	}
	used := make(map[string]bool)
	for _, other := range state.Workloads {
		if other.GroupName == wl.GroupName && other.ID != wl.ID && other.NodeID != "" {
			used[other.NodeID] = true
		}
	}
	return used
}

// reconcileReplicas converges parent's replica children toward the desired
// count: it creates missing children, spread across nodes, removes
// children beyond the count, and sets the parent's aggregate phase — Running
// only when every desired child is Running, otherwise Pending. It runs every
// cycle, so capacity added later is used without resubmitting the parent, and
// it leaves existing healthy children untouched.
func (r *Reconciler) reconcileReplicas(ctx context.Context, parent types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) {
	n := replicas(parent)
	group := replicaGroupName(parent)
	children := replicaChildren(state, parent)

	desired := make(map[string]bool, n)
	running, assigned, ready, healthy := 0, 0, 0, 0
	var noRoom error
	for i := range n {
		id := replicaChildID(parent, i)
		desired[id] = true
		if c, ok := children[id]; ok {
			assigned++
			if c.Phase == types.PhaseRunning {
				running++
				if nodeState, ok := actual[c.NodeID]; ok &&
					!nodeState.ReportedAt.Before(c.PlacedAt) && observedHealthy(c, actual) {
					healthy++
				}
				if replicaMatches(parent, c, i, group) {
					ready++
				}
			}
			continue
		}
		child := replicaChild(parent, i, group)
		// Held from the choice to the write, so two placements cannot both
		// take the last room on a node.
		r.ctrl.submitMu.Lock()
		nodeID, _, _, err := r.ctrl.pickNodeFor(child, siblingNodes(r.ctrl.peer.State(), child))
		if err == nil {
			child.NodeID = nodeID
			child.Phase = types.PhasePending
			_, err = r.ctrl.peer.CreateWorkload(child)
		} else {
			noRoom = err
			r.ctrl.submitMu.Unlock()
			continue // reported below; retried next cycle
		}
		r.ctrl.submitMu.Unlock()
		if err != nil {
			slog.Warn("reconciler: apply replica child failed",
				"workload", parent.ID, "replica", i, "err", err)
			continue
		}
		assigned++
	}

	for id, c := range children {
		if desired[id] {
			continue
		}
		if err := r.ctrl.removeWorkloads(ctx, []types.Workload{c}); err != nil {
			slog.Warn("reconciler: remove surplus replica failed", "workload", id, "err", err)
		}
	}

	if assigned < n {
		slog.Warn("reconciler: not enough healthy nodes for replicas",
			"workload", parent.ID, "desired", n, "assigned", assigned, "err", noRoom)
	}
	phase := types.PhasePending
	if ready == n {
		phase = types.PhaseRunning
	}
	if parent.Phase != phase {
		parent.Phase = phase
		if _, err := r.ctrl.peer.UpdateWorkload(parent); err != nil {
			slog.Warn("reconciler: apply parent phase failed", "workload", parent.ID, "err", err)
		}
	}
	// Change one child at a time. The next child is left alone until this
	// replacement has been placed and reported running on a later cycle.
	isApp := parent.Container != nil && parent.Container.Labels[types.LabelRelease] != ""
	if assigned == n && len(children) == n && ready < n {
		allUp := running == n && healthy == n
		if isApp {
			// An app's replica counts only if it passes its health check or
			// has stayed up, so a broken release stops after one replica.
			for _, c := range children {
				allUp = allUp && r.appServing(c, actual)
			}
		}
		for i := range n {
			child := children[replicaChildID(parent, i)]
			// Replacing a replica already seen to be broken costs nothing, and
			// is how a rollback gets past one.
			broken := isApp && appBroken(child, actual)
			if replicaMatches(parent, child, i, group) || !(allUp || broken) {
				continue
			}
			// Do not take a replica down to put back one that would not fit.
			desired := replicaChild(parent, i, group)
			var err error
			if hasVolumes(child) || hasVolumes(desired) {
				err = r.ctrl.roomOnNode(child, desired)
			} else if !desired.Reserves().IsZero() {
				others := siblingNodes(r.ctrl.peer.State(), child)
				_, err = selectNode(r.ctrl.peer.State(), desired, others, child.ID)
			}
			if err != nil {
				noRoom = err
				slog.Warn("reconciler: rolling replica update waits for room", "workload", child.ID, "err", err)
				break
			}
			if hasVolumes(child) || hasVolumes(desired) {
				if err := r.replaceInPlace(ctx, child, desired); err != nil {
					slog.Warn("reconciler: rolling replica update failed", "workload", child.ID, "err", err)
				}
			} else if err := r.ctrl.removeWorkloads(ctx, []types.Workload{child}); err != nil {
				slog.Warn("reconciler: rolling replica removal failed", "workload", child.ID, "err", err)
			}
			break
		}
	}
	switch {
	case noRoom != nil:
		r.ctrl.setPlaceError(parent.ID, noRoom.Error())
	case assigned == n:
		r.ctrl.setPlaceError(parent.ID, "")
	}
}

// replaceInPlace rolls a replica that keeps data on its node: it stops the old
// containers, leaving named volumes, and writes the new spec to the same
// record. Removing the record would let the replacement start on another node
// with empty volumes.
func (r *Reconciler) replaceInPlace(ctx context.Context, child, desired types.Workload) error {
	node, ok := r.ctrl.peer.State().Nodes[child.NodeID]
	if !ok {
		return fmt.Errorf("its node %q is not in the cluster", child.NodeID)
	}
	if err := r.ctrl.removeFromNode(ctx, node.Address, node.TLSCert, child); err != nil {
		return fmt.Errorf("stop on node %s: %w", child.NodeID, err)
	}
	desired.NodeID = child.NodeID
	desired.Phase = types.PhasePending
	desired.Revision = child.Revision
	_, err := r.ctrl.peer.UpdateWorkload(desired)
	return err
}

// appServing reports whether an app's replica is known to be working.
func (r *Reconciler) appServing(c types.Workload, actual map[string]types.ActualWorkloadState) bool {
	return appUp(c, actual) && (c.Container.Labels[types.LabelHealth] != "" ||
		!actual[c.NodeID].ReportedAt.Before(c.PlacedAt.Add(r.ctrl.minRunning)))
}

// appBroken reports whether there is evidence that a replica is not working.
// Silence, or a report taken before it was placed, is not evidence.
func appBroken(c types.Workload, actual map[string]types.ActualWorkloadState) bool {
	if nodeSilent(actual, c.NodeID) || actual[c.NodeID].ReportedAt.Before(c.PlacedAt) {
		return false
	}
	if c.Phase == types.PhaseFailed {
		return true
	}
	found, ok := reportedContainer(c, actual[c.NodeID])
	return !ok || found.State == types.StateExited || found.Health == types.Unhealthy
}

func replicaMatches(parent, child types.Workload, index int, group string) bool {
	desired := replicaChild(parent, index, group)
	return child.Kind == desired.Kind && child.Rollout == desired.Rollout &&
		reflect.DeepEqual(child.Container, desired.Container) &&
		reflect.DeepEqual(child.Stack, desired.Stack)
}

// tryPlace places wl, keeping its existing node assignment when that node is
// healthy and not excluded, otherwise picking a healthy node not in excluded.
//
// A workload moves off its assigned node only when mayRelocate allows it
// (the fencing policy). Otherwise it is retried on that node when the node
// is usable, and left alone when not.
func (r *Reconciler) tryPlace(ctx context.Context, wl types.Workload, excluded map[string]bool) {
	// Held until the assignment is written, so two placements cannot both take
	// the last room on a node.
	r.ctrl.submitMu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			r.ctrl.submitMu.Unlock()
		}
	}
	defer unlock()
	state := r.ctrl.peer.State()
	actual := r.actual.AllStates()
	nodeID, addr, certDER, err := r.assignedNode(wl, excluded)
	lost := false
	if wl.NodeID != "" {
		lost, _ = r.nodeLost(state, actual, wl.NodeID)
	}
	if err != nil || lost {
		if ok, reason := r.mayRelocate(wl, state, actual); ok {
			avoid := make(map[string]bool, len(excluded)+1)
			for id := range excluded {
				avoid[id] = true
			}
			for id := range state.Nodes {
				if l, _ := r.nodeLost(state, actual, id); l {
					avoid[id] = true
				}
			}
			if wl.NodeID != "" {
				avoid[wl.NodeID] = true
			}
			n, pickErr := selectNode(state, wl, avoid, wl.ID)
			nodeID, addr, certDER, err = n.ID, n.Address, n.TLSCert, pickErr
		} else if err != nil {
			slog.Warn("reconciler: not moving workload off its unusable node",
				"workload", wl.ID, "node", wl.NodeID, "err", err, "reason", reason)
			return
		}
	}
	if err != nil {
		r.ctrl.setPlaceError(wl.ID, "cannot place: "+err.Error())
		slog.Warn("reconciler: cannot place workload", "workload", wl.ID, "err", err)
		return
	}

	wl.NodeID = nodeID
	wl.Phase = types.PhaseScheduled
	wl.ScheduledAt = time.Now()
	// Refused if the workload changed since this cycle read it; the next cycle
	// acts on the newer one.
	committed, err := r.ctrl.peer.UpdateWorkload(wl)
	unlock()
	if err != nil {
		slog.Warn("reconciler: apply scheduled failed", "workload", wl.ID, "err", err)
		return
	}

	// Resolve config and secret refs into env vars/files before placing, the
	// same way scheduleAndPlace does for the initial submit — otherwise a
	// reconciler-driven re-placement (after a crash, reboot, or manual
	// removal) would run with the refs unresolved.
	placed, err := r.ctrl.resolveConfigRefs(committed)
	if err != nil {
		r.ctrl.setPlaceError(wl.ID, "resolve config: "+err.Error())
		slog.Warn("reconciler: resolve config failed", "workload", wl.ID, "err", err)
		committed.Phase = types.PhaseFailed
		_, _ = r.ctrl.peer.UpdateWorkload(committed)
		return
	}
	placed, err = r.ctrl.resolveSecrets(ctx, placed)
	if err != nil {
		r.ctrl.setPlaceError(wl.ID, "resolve secrets: "+err.Error())
		slog.Warn("reconciler: resolve secrets failed", "workload", wl.ID, "err", err)
		committed.Phase = types.PhaseFailed
		_, _ = r.ctrl.peer.UpdateWorkload(committed)
		return
	}

	placed.SpecHash = types.SpecHash(committed)
	if err := r.ctrl.placeOnNode(ctx, addr, certDER, placed); err != nil {
		r.ctrl.setPlaceError(wl.ID, redactSecrets(err.Error(), secretValues(committed, placed))) // nerdctl's own words
		slog.Warn("reconciler: place failed", "workload", wl.ID, "node", nodeID, "err", err)
		committed.Phase = types.PhaseFailed
		_, _ = r.ctrl.peer.UpdateWorkload(committed)
		return
	}

	r.ctrl.setPlaceError(wl.ID, "")
	committed.Phase = types.PhaseRunning
	committed.PlacedAt = time.Now()
	if _, err := r.ctrl.peer.UpdateWorkload(committed); err != nil {
		slog.Warn("reconciler: apply running failed", "workload", wl.ID, "err", err)
		return
	}
	slog.Info("reconciler: workload placed", "workload", wl.ID, "node", nodeID)
}

func (r *Reconciler) assignedNode(wl types.Workload, excluded map[string]bool) (nodeID, addr string, certDER []byte, err error) {
	if wl.NodeID == "" || excluded[wl.NodeID] {
		return "", "", nil, fmt.Errorf("no usable assignment")
	}
	n, ok := r.ctrl.peer.State().Nodes[wl.NodeID]
	// A drained node that still reports keeps its volumes' workloads: a
	// restart there must not become a move to an empty volume.
	keeps := ok && n.Status == types.NodeDraining && hasVolumes(wl) &&
		!r.silentFor(r.actual.AllStates(), wl.NodeID, staleReportAge)
	if !ok || (n.Status != types.NodeHealthy && !keeps) {
		return "", "", nil, fmt.Errorf("assigned node %q not healthy", wl.NodeID)
	}
	return n.ID, n.Address, n.TLSCert, nil
}

// nodeLost reports whether nodeID can be treated as gone for good: removed
// from the cluster, or (with --node-dead-after) silent for longer than the
// threshold while this leader has been watching at least that long.
func (r *Reconciler) nodeLost(state internraft.ClusterState, actual map[string]types.ActualWorkloadState, nodeID string) (bool, string) {
	if _, ok := state.Nodes[nodeID]; !ok {
		return true, "removed from the cluster"
	}
	if r.nodeDeadAfter > 0 && r.silentFor(actual, nodeID, r.nodeDeadAfter) {
		return true, fmt.Sprintf("no report for longer than --node-dead-after (%s)", r.nodeDeadAfter)
	}
	return false, ""
}

// staleReportAge is how old a node's last report may be before the
// reconciler stops trusting it.
const staleReportAge = 2 * time.Minute

// nodeGone reports whether workloads still running or scheduled on nodeID
// should be moved off it: the node is lost (nodeLost), or an operator
// drained it and it has stopped reporting. A drained node that still reports
// keeps its running workloads; drain alone does not evict them.
func (r *Reconciler) nodeGone(state internraft.ClusterState, actual map[string]types.ActualWorkloadState, nodeID string) (bool, string) {
	if lost, why := r.nodeLost(state, actual, nodeID); lost {
		return true, why
	}
	if state.Nodes[nodeID].Status == types.NodeDraining && r.silentFor(actual, nodeID, staleReportAge) {
		return true, "drained and no longer reporting"
	}
	return false, ""
}

// silentFor reports whether nodeID has sent no report for longer than d
// while this leader has been watching for at least d.
func (r *Reconciler) silentFor(actual map[string]types.ActualWorkloadState, nodeID string, d time.Duration) bool {
	if r.leaderSince.IsZero() || time.Since(r.leaderSince) < d {
		return false
	}
	st, ok := actual[nodeID]
	return !ok || time.Since(st.ReportedAt) > d
}

// mayRelocate is the fencing policy: whether wl may be placed on a node
// other than its assigned one. A workload on an unreachable node is
// ambiguous — it may still be running there — so it moves only if it was
// never assigned, is a replica (losing one is what replicas are for), or its
// node was drained or is lost (nodeLost). Workloads that declare volumes,
// replicas included, need Relocatable, since moving them abandons their data.
func (r *Reconciler) mayRelocate(wl types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) (bool, string) {
	switch {
	case wl.NodeID == "":
		return true, ""
	case hasVolumes(wl) && !relocatable(wl):
		return false, "it declares volumes; set relocatable to allow moving it"
	case wl.GroupName != "":
		return true, ""
	}
	if n, ok := state.Nodes[wl.NodeID]; ok && n.Status == types.NodeDraining {
		return true, ""
	}
	if lost, _ := r.nodeLost(state, actual, wl.NodeID); lost {
		return true, ""
	}
	return false, "its node may still be running it; drain or remove the node, or set --node-dead-after"
}

// hasVolumes reports whether wl keeps data on its node: a container volume
// other than staged secret/config files, or any compose volume. An
// unparsable compose file counts as having volumes.
func hasVolumes(wl types.Workload) bool {
	if wl.Container != nil {
		for _, v := range wl.Container.Volumes {
			if t := v.EffectiveType(); t != types.VolumeTypeSecret && t != types.VolumeTypeConfig {
				return true
			}
		}
	}
	if wl.Stack != nil {
		var doc struct {
			Services map[string]struct {
				Volumes []any `yaml:"volumes"`
			} `yaml:"services"`
			Volumes map[string]any `yaml:"volumes"`
		}
		if err := yaml.Unmarshal([]byte(wl.Stack.ComposeYAML), &doc); err != nil {
			return true
		}
		if len(doc.Volumes) > 0 {
			return true
		}
		for _, svc := range doc.Services {
			if len(svc.Volumes) > 0 {
				return true
			}
		}
	}
	return false
}

func relocatable(wl types.Workload) bool {
	return (wl.Container != nil && wl.Container.Relocatable) || (wl.Stack != nil && wl.Stack.Relocatable)
}

// replicas returns the desired replica count for a workload (minimum 1).
func replicas(wl types.Workload) int {
	if wl.Container != nil && wl.Container.Replicas > 1 {
		return wl.Container.Replicas
	}
	if wl.Stack != nil && wl.Stack.Replicas > 1 {
		return wl.Stack.Replicas
	}
	return 1
}

func replicaChildID(parent types.Workload, index int) string {
	return types.ReplicaChildID(parent.ID, index)
}

// replicaChild clones parent into a new leaf Workload with a disambiguated name
// and the given group name linking it back to the parent.
func replicaChild(parent types.Workload, index int, groupName string) types.Workload {
	child := parent
	child.ID = replicaChildID(parent, index)
	child.GroupName = groupName
	// Each child gets its own host ports from the FSM; inheriting the
	// parent's would make siblings on one node collide.
	child.PortAllocations = nil
	if parent.Container != nil {
		spec := *parent.Container
		spec.Name = fmt.Sprintf("%s-%d", parent.Container.Name, index)
		spec.Replicas = 1
		child.Container = &spec
	}
	if parent.Stack != nil {
		spec := *parent.Stack
		spec.Name = fmt.Sprintf("%s-%d", parent.Stack.Name, index)
		spec.Replicas = 1
		child.Stack = &spec
	}
	return child
}

// checkScheduled resolves a workload left in PhaseScheduled, which happens
// when a leader dies between committing the assignment and completing the
// PlaceWorkload RPC. Once no placement is in flight here and one reconcile
// interval has passed, a fresh report showing it healthy on its node marks
// it Running; otherwise it is placed again on the same node, which is
// idempotent. Whether it may instead move while that node is unusable is
// the fencing policy's decision (see tryPlace).
func (r *Reconciler) checkScheduled(ctx context.Context, wl types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) {
	if r.ctrl.placementInFlight(wl.ID) || time.Since(wl.ScheduledAt) < reconcileInterval {
		return
	}
	if observedHealthy(wl, actual) {
		wl.Phase = types.PhaseRunning
		wl.PlacedAt = time.Now()
		if _, err := r.ctrl.peer.UpdateWorkload(wl); err != nil {
			slog.Warn("reconciler: apply running failed", "workload", wl.ID, "err", err)
			return
		}
		slog.Info("reconciler: scheduled workload found running on its node", "workload", wl.ID, "node", wl.NodeID)
		return
	}
	slog.Info("reconciler: re-placing workload stranded in scheduled", "workload", wl.ID, "node", wl.NodeID)
	r.tryPlace(ctx, wl, siblingNodes(state, wl))
}

// observedHealthy reports whether a fresh report from wl's node, taken after
// it was scheduled, shows it running: a running container, or a stack with
// at least one service and none unhealthy. Reports without state fall back
// to presence.
func observedHealthy(wl types.Workload, actual map[string]types.ActualWorkloadState) bool {
	nodeState, ok := actual[wl.NodeID]
	if !ok || time.Since(nodeState.ReportedAt) > staleReportAge ||
		nodeState.ReportedAt.Before(wl.ScheduledAt.Truncate(time.Second)) {
		return false
	}
	switch wl.Kind {
	case types.KindContainer:
		if c, found := reportedContainer(wl, nodeState); found {
			return c.State == types.StateRunning || c.State == ""
		}
	case types.KindStack:
		for _, s := range nodeState.Stacks {
			if s.WorkloadID == wl.ID {
				return len(s.Services) > 0 && len(unhealthyServices(wl, s)) == 0
			}
		}
	}
	return false
}

func (r *Reconciler) checkRunning(ctx context.Context, wl types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) {
	nodeState, ok := actual[wl.NodeID]
	if !ok {
		return // no report from this node yet — assume still running
	}
	if time.Since(nodeState.ReportedAt) > staleReportAge {
		return // stale report — agent may be restarting; don't flip phase
	}
	if nodeState.ReportedAt.Before(wl.PlacedAt.Truncate(time.Second)) {
		return // taken before the last placement; it cannot show its result
	}

	switch wl.Kind {
	case types.KindContainer:
		if wl.Container == nil {
			return
		}
		c, found := reportedContainer(wl, nodeState)
		switch {
		case !found:
			r.markAbsent(wl)
		case c.State == types.StateExited && wl.Container.RestartPolicy.RestartsAfter(c.ExitCode):
			slog.Info("reconciler: container exited; restarting in place per restart policy",
				"workload", wl.ID, "node", wl.NodeID, "exit_code", c.ExitCode, "policy", wl.Container.RestartPolicy.Effective())
			r.ctrl.noteRetry(wl.ID, fmt.Sprintf("the container exited with code %d; restarting it (restart policy %s)", c.ExitCode, wl.Container.RestartPolicy.Effective()))
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		case c.State == types.StateExited:
			slog.Info("reconciler: container exited; stopping workload per restart policy",
				"workload", wl.ID, "node", wl.NodeID, "exit_code", c.ExitCode, "policy", wl.Container.RestartPolicy.Effective())
			wl.Phase = types.PhaseStopped
			_, _ = r.ctrl.peer.UpdateWorkload(wl)
		case c.State == "created":
			// Created but never started (e.g. the agent died mid-run).
			r.ctrl.noteRetry(wl.ID, "the container was created but never started")
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		case c.State == types.StateRunning && c.Replace:
			// The node replaces it in one step, so it is down only while the
			// new one starts.
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		case c.State == types.StateRunning:
			r.checkHealth(ctx, wl, c)
		}
	case types.KindStack:
		var st *types.ActualStack
		for i := range nodeState.Stacks {
			if nodeState.Stacks[i].WorkloadID == wl.ID {
				st = &nodeState.Stacks[i]
				break
			}
		}
		if st == nil {
			r.markAbsent(wl)
			return
		}
		if unhealthy := unhealthyServices(wl, *st); len(unhealthy) > 0 {
			// `compose up -d` on the same node recreates missing services and
			// restarts exited ones in place.
			slog.Warn("reconciler: stack services not running; re-placing in place",
				"workload", wl.ID, "node", wl.NodeID, "services", unhealthy)
			r.ctrl.noteRetry(wl.ID, "services not running: "+describeServices(unhealthy, *st))
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		} else {
			r.ctrl.clearRetry(wl.ID)
		}
	}
}

// markAbsent marks a running workload missing from its node's report failed;
// the next cycle re-places it.
func (r *Reconciler) markAbsent(wl types.Workload) {
	slog.Warn("reconciler: running workload absent from actual state; marking failed",
		"workload", wl.ID, "node", wl.NodeID)
	wl.Phase = types.PhaseFailed
	_, _ = r.ctrl.peer.UpdateWorkload(wl)
}

// reportedContainer returns wl's standalone container from a node report.
func reportedContainer(wl types.Workload, nodeState types.ActualWorkloadState) (types.ActualContainer, bool) {
	for _, c := range nodeState.Containers {
		if c.WorkloadID == wl.ID && c.ComposeProject == "" {
			return c, true
		}
	}
	return types.ActualContainer{}, false
}

// checkStopped returns a stopped container workload to Running when a fresh
// report shows its container running again (e.g. started from the console).
func (r *Reconciler) checkStopped(wl types.Workload, actual map[string]types.ActualWorkloadState) {
	if wl.Kind != types.KindContainer {
		return
	}
	nodeState, ok := actual[wl.NodeID]
	if !ok || time.Since(nodeState.ReportedAt) > staleReportAge {
		return
	}
	if c, found := reportedContainer(wl, nodeState); found && c.State == types.StateRunning {
		wl.Phase = types.PhaseRunning
		wl.PlacedAt = time.Now()
		_, _ = r.ctrl.peer.UpdateWorkload(wl)
	}
}

// unhealthyServices returns the services declared by wl's compose file that
// the report shows neither running nor finished. A service is satisfied by a
// running, restarting or paused container, or one that exited 0 (a one-shot
// job that completed). Services gated behind compose profiles are skipped,
// since a plain `compose up` never starts them. It returns nil when the
// report carries no state (a node predating ActualContainer.State) or the
// compose file cannot be parsed, so nothing is concluded from missing data.
// describeServices says what the reported containers of the named services are
// doing, e.g. "api (exited 1), db (missing)".
func describeServices(names []string, st types.ActualStack) string {
	var parts []string
	for _, name := range names {
		desc := "missing"
		for _, c := range st.Services {
			if c.ComposeService != name {
				continue
			}
			desc = c.State
			if c.State == types.StateExited {
				desc = fmt.Sprintf("exited %d", c.ExitCode)
			} else if desc == "" {
				desc = "state unknown"
			}
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", name, desc))
	}
	return strings.Join(parts, ", ")
}

func unhealthyServices(wl types.Workload, st types.ActualStack) []string {
	if wl.Stack == nil {
		return nil
	}
	declared, err := defaultComposeServices(wl.Stack.ComposeYAML)
	if err != nil {
		return nil
	}
	known := false
	satisfied := make(map[string]bool)
	for _, c := range st.Services {
		if c.State == "" {
			continue
		}
		known = true
		switch {
		case c.State == types.StateRunning, c.State == "restarting", c.State == "paused",
			c.State == types.StateExited && c.ExitCode == 0:
			satisfied[c.ComposeService] = true
		}
	}
	if !known && len(st.Services) > 0 {
		return nil
	}
	var out []string
	for _, name := range declared {
		if !satisfied[name] {
			out = append(out, name)
		}
	}
	return out
}

// defaultComposeServices returns the sorted names of the services a plain
// `compose up` starts: every declared service without a profiles key.
func defaultComposeServices(composeYAML string) ([]string, error) {
	var doc struct {
		Services map[string]struct {
			Profiles []string `yaml:"profiles"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(doc.Services))
	for name, svc := range doc.Services {
		if len(svc.Profiles) == 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}
