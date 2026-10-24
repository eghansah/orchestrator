package control

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"gopkg.in/yaml.v3"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

const reconcileInterval = 30 * time.Second

// Reconciler watches desired state in Raft and converges actual container state
// toward it. It only acts when running on the leader node.
type Reconciler struct {
	ctrl   *Server
	actual ActualStateSource
}

// ActualStateSource supplies the latest per-node actual-state reports
// (*agent.Agent in production).
type ActualStateSource interface {
	AllStates() map[string]types.ActualWorkloadState
}

func NewReconciler(ctrl *Server, actual ActualStateSource) *Reconciler {
	return &Reconciler{ctrl: ctrl, actual: actual}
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
		}
	}
}

func (r *Reconciler) reconcile(ctx context.Context) {
	if !r.ctrl.peer.IsLeader() {
		return
	}
	// Cheap no-op once every alias is name-bound.
	r.ctrl.MigrateHeadlessTargets()
	state := r.ctrl.peer.State()
	actual := r.actual.AllStates()

	for _, wl := range state.Workloads {
		if wl.Phase == types.PhaseRemoving {
			if err := r.ctrl.removeWorkloads(ctx, removalTargets(state, wl)); err != nil {
				slog.Warn("reconciler: removal retry failed", "workload", wl.ID, "err", err)
			}
			continue
		}
		if isReplicaParent(wl) {
			// A parent is a template with aggregate status; it never runs
			// itself, so it is neither placed nor checked for existence.
			r.reconcileReplicas(ctx, wl, state)
			continue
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

// siblingNodes returns the nodes occupied by the other members of wl's
// replica group (nil for a non-replica). Replicas are spread one per node, so
// these nodes are excluded when (re)placing wl.
func siblingNodes(state internraft.ClusterState, wl types.Workload) map[string]bool {
	if wl.GroupName == "" {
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
// count: it creates missing children on nodes no sibling occupies, removes
// children beyond the count, and sets the parent's aggregate phase — Running
// only when every desired child is Running, otherwise Pending. It runs every
// cycle, so capacity added later is used without resubmitting the parent, and
// it leaves existing healthy children untouched.
func (r *Reconciler) reconcileReplicas(ctx context.Context, parent types.Workload, state internraft.ClusterState) {
	n := replicas(parent)
	group := replicaGroupName(parent)
	children := replicaChildren(state, parent)

	used := make(map[string]bool)
	for _, c := range children {
		if c.NodeID != "" {
			used[c.NodeID] = true
		}
	}

	desired := make(map[string]bool, n)
	running, assigned := 0, 0
	for i := range n {
		id := replicaChildID(parent, i)
		desired[id] = true
		if c, ok := children[id]; ok {
			assigned++
			if c.Phase == types.PhaseRunning {
				running++
			}
			continue
		}
		nodeID, _, _, err := r.ctrl.pickNodeExcluding(used)
		if err != nil {
			continue // reported below; retried next cycle
		}
		child := replicaChild(parent, i, group)
		child.NodeID = nodeID
		child.Phase = types.PhasePending
		if err := r.ctrl.peer.ApplyWorkload(child); err != nil {
			slog.Warn("reconciler: apply replica child failed",
				"workload", parent.ID, "replica", i, "err", err)
			continue
		}
		used[nodeID] = true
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
			"workload", parent.ID, "desired", n, "assigned", assigned)
	}
	phase := types.PhasePending
	if running == n {
		phase = types.PhaseRunning
	}
	if parent.Phase != phase {
		parent.Phase = phase
		if err := r.ctrl.peer.ApplyWorkload(parent); err != nil {
			slog.Warn("reconciler: apply parent phase failed", "workload", parent.ID, "err", err)
		}
	}
}

// tryPlace places wl, keeping its existing node assignment when that node is
// healthy and not excluded, otherwise picking a healthy node not in excluded.
func (r *Reconciler) tryPlace(ctx context.Context, wl types.Workload, excluded map[string]bool) {
	nodeID, addr, certDER, err := r.assignedNode(wl, excluded)
	if err != nil {
		nodeID, addr, certDER, err = r.ctrl.pickNodeExcluding(excluded)
	}
	if err != nil {
		slog.Warn("reconciler: no healthy node", "workload", wl.ID, "err", err)
		return
	}

	wl.NodeID = nodeID
	wl.Phase = types.PhaseScheduled
	wl.ScheduledAt = time.Now()
	if err := r.ctrl.peer.ApplyWorkload(wl); err != nil {
		slog.Warn("reconciler: apply scheduled failed", "workload", wl.ID, "err", err)
		return
	}

	// Read back so we have FSM-assigned port allocations.
	committed, ok := r.ctrl.peer.State().Workloads[wl.ID]
	if !ok {
		slog.Warn("reconciler: workload vanished after apply", "workload", wl.ID)
		return
	}

	// Resolve config and secret refs into env vars/files before placing, the
	// same way scheduleAndPlace does for the initial submit — otherwise a
	// reconciler-driven re-placement (after a crash, reboot, or manual
	// removal) would run with the refs unresolved.
	placed, err := r.ctrl.resolveConfigRefs(committed)
	if err != nil {
		slog.Warn("reconciler: resolve config failed", "workload", wl.ID, "err", err)
		committed.Phase = types.PhaseFailed
		_ = r.ctrl.peer.ApplyWorkload(committed)
		return
	}
	placed, err = r.ctrl.resolveSecrets(ctx, placed)
	if err != nil {
		slog.Warn("reconciler: resolve secrets failed", "workload", wl.ID, "err", err)
		committed.Phase = types.PhaseFailed
		_ = r.ctrl.peer.ApplyWorkload(committed)
		return
	}

	placed.SpecHash = types.SpecHash(committed)
	if err := r.ctrl.placeOnNode(ctx, addr, certDER, placed); err != nil {
		slog.Warn("reconciler: place failed", "workload", wl.ID, "node", nodeID, "err", err)
		committed.Phase = types.PhaseFailed
		_ = r.ctrl.peer.ApplyWorkload(committed)
		return
	}

	committed.Phase = types.PhaseRunning
	committed.PlacedAt = time.Now()
	if err := r.ctrl.peer.ApplyWorkload(committed); err != nil {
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
	if !ok || n.Status != types.NodeHealthy {
		return "", "", nil, fmt.Errorf("assigned node %q not healthy", wl.NodeID)
	}
	return n.ID, n.Address, n.TLSCert, nil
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
// idempotent. While that node is not healthy the workload stays put: it may
// be running there, and moving it is the fencing policy's decision.
func (r *Reconciler) checkScheduled(ctx context.Context, wl types.Workload, state internraft.ClusterState, actual map[string]types.ActualWorkloadState) {
	if r.ctrl.placementInFlight(wl.ID) || time.Since(wl.ScheduledAt) < reconcileInterval {
		return
	}
	if observedHealthy(wl, actual) {
		wl.Phase = types.PhaseRunning
		wl.PlacedAt = time.Now()
		if err := r.ctrl.peer.ApplyWorkload(wl); err != nil {
			slog.Warn("reconciler: apply running failed", "workload", wl.ID, "err", err)
			return
		}
		slog.Info("reconciler: scheduled workload found running on its node", "workload", wl.ID, "node", wl.NodeID)
		return
	}
	if n, ok := state.Nodes[wl.NodeID]; !ok || n.Status != types.NodeHealthy {
		slog.Warn("reconciler: scheduled workload's node is not healthy; leaving it assigned",
			"workload", wl.ID, "node", wl.NodeID)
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
	if !ok || time.Since(nodeState.ReportedAt) > 2*time.Minute ||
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
	if time.Since(nodeState.ReportedAt) > 2*time.Minute {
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
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		case c.State == types.StateExited:
			slog.Info("reconciler: container exited; stopping workload per restart policy",
				"workload", wl.ID, "node", wl.NodeID, "exit_code", c.ExitCode, "policy", wl.Container.RestartPolicy.Effective())
			wl.Phase = types.PhaseStopped
			_ = r.ctrl.peer.ApplyWorkload(wl)
		case c.State == "created":
			// Created but never started (e.g. the agent died mid-run).
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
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
			r.tryPlace(ctx, wl, siblingNodes(state, wl))
		}
	}
}

// markAbsent marks a running workload missing from its node's report failed;
// the next cycle re-places it.
func (r *Reconciler) markAbsent(wl types.Workload) {
	slog.Warn("reconciler: running workload absent from actual state; marking failed",
		"workload", wl.ID, "node", wl.NodeID)
	wl.Phase = types.PhaseFailed
	_ = r.ctrl.peer.ApplyWorkload(wl)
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
	if !ok || time.Since(nodeState.ReportedAt) > 2*time.Minute {
		return
	}
	if c, found := reportedContainer(wl, nodeState); found && c.State == types.StateRunning {
		wl.Phase = types.PhaseRunning
		wl.PlacedAt = time.Now()
		_ = r.ctrl.peer.ApplyWorkload(wl)
	}
}

// unhealthyServices returns the services declared by wl's compose file that
// the report shows neither running nor finished. A service is satisfied by a
// running, restarting or paused container, or one that exited 0 (a one-shot
// job that completed). Services gated behind compose profiles are skipped,
// since a plain `compose up` never starts them. It returns nil when the
// report carries no state (a node predating ActualContainer.State) or the
// compose file cannot be parsed, so nothing is concluded from missing data.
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
