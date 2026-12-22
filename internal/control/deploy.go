package control

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	// deployTimeout is how long a release has to be running before it fails.
	deployTimeout  = 5 * time.Minute
	deployInterval = 2 * time.Second
	// appMinRunning is how long a container without a health check must stay
	// up to count as working.
	appMinRunning = 30 * time.Second
)

// Deployer carries out releases on the leader. It only writes what should run;
// the reconciler places it. Everything it needs is in the release and the
// workload, so a new leader continues where the last one stopped.
type Deployer struct {
	ctrl   *Server
	actual ActualStateSource
	// upSince is when each release without a health check was first seen with
	// every instance running. A new leader starts counting again.
	upSince map[string]time.Time
}

func NewDeployer(ctrl *Server, actual ActualStateSource) *Deployer {
	return &Deployer{ctrl: ctrl, actual: actual, upSince: map[string]time.Time{}}
}

func (d *Deployer) Run(ctx context.Context) {
	ticker := time.NewTicker(deployInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.ctrl.deployKick:
		}
		d.step(ctx)
	}
}

// step moves every unfinished release on as far as it can without waiting.
func (d *Deployer) step(ctx context.Context) {
	if !d.ctrl.peer.IsLeader() {
		return
	}
	apps := d.ctrl.peer.State().Apps
	for _, name := range slices.Sorted(maps.Keys(apps)) {
		app := apps[name]
		if app.Removing {
			d.remove(ctx, name, app)
		} else if r, ok := app.InFlight(); ok {
			d.advance(ctx, name, r)
		} else if !app.Detached {
			d.rollBack(name, app)
		}
	}
}

func (d *Deployer) finish(app string, r types.Release, to types.ReleaseStatus, reason string) {
	if err := d.ctrl.peer.UpdateRelease(app, r.Number, r.Status, to, reason, r.Deadline); err != nil {
		slog.Warn("deploy: record result failed", "app", app, "release", r.Number, "err", err)
		return
	}
	slog.Info("deploy: release finished", "app", app, "release", r.Number, "status", to, "reason", reason)
}

// appWorkload is the workload release r of app should run as.
func appWorkload(app string, r types.Release) types.Workload {
	spec := &types.ContainerSpec{
		Name:          app,
		Image:         r.Image,
		Replicas:      max(r.Manifest.Replicas, 1),
		Namespace:     "orchestrator",
		RestartPolicy: types.RestartAlways,
		CPUMillis:     r.Manifest.CPUMillis,
		MemoryBytes:   r.Manifest.MemoryBytes,
		// The release label changes the spec every time, so each release
		// recreates the containers.
		Labels: map[string]string{types.LabelApp: app, types.LabelRelease: strconv.FormatUint(uint64(r.Number), 10)},
	}
	if r.Manifest.Health != "" {
		spec.Labels[types.LabelHealth] = r.Manifest.Health
	}
	for _, name := range slices.Sorted(maps.Keys(r.Manifest.Env)) {
		spec.Env = append(spec.Env, name+"="+r.Manifest.Env[name])
	}
	spec.Secrets = r.Manifest.Secrets
	if r.Manifest.Port != 0 {
		spec.Ports = []types.PortMapping{{ContainerPort: r.Manifest.Port, Protocol: "tcp"}}
	}
	return types.Workload{ID: types.AppObjectID(app), Kind: types.KindContainer, Phase: types.PhasePending, Container: spec}
}

func (d *Deployer) advance(ctx context.Context, app string, r types.Release) {
	if r.Status == types.ReleasePending {
		if r.Manifest.Domain != "" {
			if _, err := appDomain(d.ctrl.peer.State(), app, r.Manifest.Domain); err != nil {
				d.finish(app, r, types.ReleaseFailed, err.Error())
				return
			}
		}
		err := d.ctrl.peer.UpdateRelease(app, r.Number, r.Status, types.ReleaseDeploying, "", time.Now().Add(deployTimeout))
		if err != nil {
			slog.Warn("deploy: start failed", "app", app, "release", r.Number, "err", err)
			return
		}
		r, _ = d.ctrl.peer.State().Apps[app].InFlight()
	}
	if r.Status != types.ReleaseDeploying {
		return
	}

	state := d.ctrl.peer.State()
	desired := appWorkload(app, r)
	wl, exists := state.Workloads[desired.ID]
	current := exists && wl.Container != nil && wl.Container.Labels[types.LabelRelease] == desired.Container.Labels[types.LabelRelease]
	if time.Now().After(r.Deadline) && !(current && d.onlySilentNodesLeft(wl)) {
		reason := fmt.Sprintf("not running after %s", deployTimeout)
		if detail := d.problem(wl); detail != "" {
			reason += ": " + detail
		}
		d.finish(app, r, types.ReleaseFailed, reason)
		return
	}
	for _, other := range state.Workloads {
		if other.ID != desired.ID && other.GroupName == "" && other.Name() == app {
			d.finish(app, r, types.ReleaseFailed, fmt.Sprintf(
				"workload %s is already named %q and was not created by this app; remove or rename it", other.ID, app))
			return
		}
	}

	switch {
	case !exists:
		d.ctrl.submitMu.Lock()
		err := d.ctrl.nameFree(desired)
		if err == nil {
			desired.CreatedAt = time.Now()
			_, err = d.ctrl.peer.CreateWorkload(desired)
		}
		d.ctrl.submitMu.Unlock()
		if status.Code(err) == codes.AlreadyExists {
			d.finish(app, r, types.ReleaseFailed, status.Convert(err).Message())
			return
		}
		if err != nil {
			slog.Warn("deploy: create workload failed", "app", app, "err", err)
			return
		}
		d.ctrl.kickReconciler()

	case wl.Phase == types.PhaseRemoving:
		// wait for the teardown

	case !current:
		d.update(ctx, app, r, wl, desired)

	default:
		d.check(app, r, wl)
	}
}

// update points the app's workload at a new release.
func (d *Deployer) update(ctx context.Context, app string, r types.Release, wl, desired types.Workload) {
	// One instance and several are stored differently, so changing between
	// them replaces the workload; the next step creates the new one.
	if wl.Kind != desired.Kind || (replicas(wl) == 1) != (replicas(desired) == 1) {
		if err := d.ctrl.removeWorkloads(ctx, removalTargets(d.ctrl.peer.State(), wl)); err != nil {
			slog.Warn("deploy: remove previous workload failed", "app", app, "err", err)
		}
		return
	}
	// A release that asks for more than its node has left is started afresh on
	// one that has it, or fails now with the old release still running.
	if !isReplicaParent(desired) && wl.NodeID != "" {
		if err := d.ctrl.roomOnNode(wl, desired); err != nil {
			if _, elsewhere := selectNode(d.ctrl.peer.State(), desired.Reserves(), nil, wl.ID); elsewhere != nil {
				d.finish(app, r, types.ReleaseFailed, elsewhere.Error())
				return
			}
			if err := d.ctrl.removeWorkloads(ctx, removalTargets(d.ctrl.peer.State(), wl)); err != nil {
				slog.Warn("deploy: remove previous workload failed", "app", app, "err", err)
			}
			return
		}
	}
	updated := wl
	updated.Container = desired.Container
	updated.Phase = types.PhasePending
	if !slices.Equal(wl.Container.Ports, desired.Container.Ports) {
		updated.PortAllocations = nil
	}
	d.ctrl.setPlaceError(wl.ID, "")
	if _, err := d.ctrl.writeRedeploy(updated); err != nil {
		if status.Code(err) == codes.AlreadyExists {
			d.finish(app, r, types.ReleaseFailed, status.Convert(err).Message())
			return
		}
		slog.Warn("deploy: update workload failed", "app", app, "err", err)
		return
	}
	d.ctrl.kickReconciler()
}

// members are the workloads that run wl's current release: itself, or its
// replicas already at that release.
func (d *Deployer) members(wl types.Workload) []types.Workload {
	if !isReplicaParent(wl) {
		return []types.Workload{wl}
	}
	var members []types.Workload
	for _, child := range replicaChildren(d.ctrl.peer.State(), wl) {
		if child.Container != nil && child.Container.Labels[types.LabelRelease] == wl.Container.Labels[types.LabelRelease] {
			members = append(members, child)
		}
	}
	slices.SortFunc(members, func(a, b types.Workload) int { return cmp.Compare(a.ID, b.ID) })
	return members
}

// nodeSilent reports whether there is no recent word from a node.
func nodeSilent(actual map[string]types.ActualWorkloadState, node string) bool {
	st, ok := actual[node]
	return !ok || time.Since(st.ReportedAt) > staleReportAge
}

// appUp reports whether a fresh report shows m running its own release and, if
// it has a health check, passing it.
func appUp(m types.Workload, actual map[string]types.ActualWorkloadState) bool {
	if m.Phase != types.PhaseRunning || m.Container == nil || !observedHealthy(m, actual) ||
		actual[m.NodeID].ReportedAt.Before(m.PlacedAt) {
		return false
	}
	c, ok := reportedContainer(m, actual[m.NodeID])
	if !ok || c.Release != m.Container.Labels[types.LabelRelease] {
		return false
	}
	return m.Container.Labels[types.LabelHealth] == "" || c.Health == types.Healthy
}

// onlySilentNodesLeft reports whether every instance not yet up is on a node
// that has said nothing. That is unknown rather than failed, so the release is
// left open; it can be cancelled.
func (d *Deployer) onlySilentNodesLeft(wl types.Workload) bool {
	members := d.members(wl)
	if len(members) != replicas(wl) {
		return false
	}
	actual := d.actual.AllStates()
	silent := false
	for _, m := range members {
		switch {
		case m.NodeID == "":
			return false
		case nodeSilent(actual, m.NodeID):
			silent = true
		case !appUp(m, actual):
			return false
		}
	}
	return silent
}

// check decides whether the workload, already at release r, is up or has
// failed.
func (d *Deployer) check(app string, r types.Release, wl types.Workload) {
	members := d.members(wl)
	actual := d.actual.AllStates()
	for _, m := range members {
		if m.Phase == types.PhaseFailed && !(m.NodeID != "" && nodeSilent(actual, m.NodeID)) {
			reason := d.ctrl.placeError(m.ID)
			if reason == "" {
				reason = fmt.Sprintf("%s failed to start on node %s; see its log", m.Name(), m.NodeID)
			}
			d.finish(app, r, types.ReleaseFailed, reason)
			return
		}
	}
	up := wl.Phase == types.PhaseRunning && len(members) == replicas(wl)
	for _, m := range members {
		up = up && appUp(m, actual)
	}
	key := app + "/" + strconv.FormatUint(uint64(r.Number), 10)
	switch {
	case !up:
		delete(d.upSince, key)
		if isReplicaParent(wl) {
			// Replicas are rolled one per reconcile cycle; don't wait for the next.
			d.ctrl.kickReconciler()
		}
	case r.Manifest.Health != "":
		d.goLive(app, r)
	default:
		if d.upSince[key].IsZero() {
			d.upSince[key] = time.Now()
		}
		if time.Since(d.upSince[key]) >= d.ctrl.minRunning {
			delete(d.upSince, key)
			d.goLive(app, r)
		}
	}
}

// goLive serves the release on its domain and marks it live.
func (d *Deployer) goLive(app string, r types.Release) {
	if err := d.publish(app, r); err != nil {
		d.finish(app, r, types.ReleaseFailed, "serve on its domain: "+err.Error())
		return
	}
	d.finish(app, r, types.ReleaseLive, "")
}

// problem says what is known about why wl is not running.
func (d *Deployer) problem(wl types.Workload) string {
	ids := []string{wl.ID}
	if wl.ID != "" && isReplicaParent(wl) {
		children := replicaChildren(d.ctrl.peer.State(), wl)
		if len(children) < replicas(wl) {
			reason := fmt.Sprintf("only %d of %d replicas have a node; each needs its own", len(children), replicas(wl))
			if why := d.ctrl.placeError(wl.ID); why != "" {
				reason += ": " + why
			}
			return reason
		}
		ids = slices.Sorted(maps.Keys(children))
	}
	for _, id := range ids {
		if reason := d.ctrl.placeError(id); reason != "" {
			return reason
		}
	}
	actual := d.actual.AllStates()
	for _, m := range d.members(wl) {
		if c, ok := reportedContainer(m, actual[m.NodeID]); ok {
			if c.HealthDetail != "" {
				return c.HealthDetail
			}
			if c.State == types.StateExited {
				return fmt.Sprintf("the container exited with code %d", c.ExitCode)
			}
		}
	}
	return ""
}

// ── RPCs ──────────────────────────────────────────────────────────────────────

func (s *Server) Deploy(ctx context.Context, req *gen.DeployRequest) (*gen.Release, error) {
	m := req.GetManifest()
	if m == nil {
		return nil, status.Error(codes.InvalidArgument, "manifest is required")
	}
	manifest := types.AppManifest{
		Name: m.Name, Image: m.Image, Port: m.Port, Replicas: int(m.Replicas), Env: m.Env, Health: m.Health, Domain: m.Domain,
		CPUMillis: m.CpuMillis, MemoryBytes: m.MemoryBytes,
	}
	for _, sec := range m.Secrets {
		secret := types.ServiceSecret{Name: sec.Name, Target: sec.Target}
		if sec.Global != "" {
			secret.Scope = types.SecretScopeGlobal
			if sec.Global != sec.Name {
				secret.Global = sec.Global
			}
		}
		manifest.Secrets = append(manifest.Secrets, secret)
	}
	r, err := s.CreateRelease(ctx, manifest, req.Commit)
	if err != nil {
		return nil, err
	}
	kick(s.deployKick)
	return releaseToProto(s.peer.State().Apps[m.Name], r), nil
}

// findRelease returns release number of app, or with number 0 the newest.
func (s *Server) findRelease(app string, number uint32) (types.Release, types.App, error) {
	a, ok := s.peer.State().Apps[app]
	if !ok {
		return types.Release{}, a, status.Errorf(codes.NotFound, "no app %q; see the list of apps", app)
	}
	for _, r := range slices.Backward(a.Releases) {
		if number == 0 || r.Number == number {
			return r, a, nil
		}
	}
	return types.Release{}, a, status.Errorf(codes.NotFound, "app %q has no release %d", app, number)
}

func (s *Server) GetRelease(_ context.Context, req *gen.GetReleaseRequest) (*gen.Release, error) {
	r, app, err := s.findRelease(req.App, req.Number)
	if err != nil {
		return nil, err
	}
	return releaseToProto(app, r), nil
}

// CancelRelease stops an unfinished release. It does not roll anything back.
func (s *Server) CancelRelease(_ context.Context, req *gen.CancelReleaseRequest) (*gen.Release, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	r, _, err := s.findRelease(req.App, 0)
	if err != nil {
		return nil, err
	}
	if r.Status.Finished() {
		return nil, status.Errorf(codes.FailedPrecondition, "app %q has no deploy in progress; release %d is %s", req.App, r.Number, r.Status)
	}
	if err := s.peer.UpdateRelease(req.App, r.Number, r.Status, types.ReleaseCancelled, "cancelled by request", r.Deadline); err != nil {
		return nil, raftStatus(err, "cancel release: %v", err)
	}
	return s.GetRelease(context.Background(), &gen.GetReleaseRequest{App: req.App, Number: r.Number})
}

// ── Helpers shared with the reconciler ────────────────────────────────────────

func kick(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default: // one is already waiting
	}
}

// kickReconciler asks for a reconcile now rather than at the next interval.
func (s *Server) kickReconciler() { kick(s.reconcileKick) }
