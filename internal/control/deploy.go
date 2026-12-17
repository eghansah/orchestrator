package control

import (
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

	appLabel     = "orchestrator.app"
	releaseLabel = "orchestrator.release"
)

// appWorkloadID is fixed for an app, so that a retry after a leader change
// finds the workload instead of creating a second one.
func appWorkloadID(app string) string { return "app-" + app }

// Deployer carries out releases on the leader. It only writes what should run;
// the reconciler places it. Everything it needs is in the release and the
// workload, so a new leader continues where the last one stopped.
type Deployer struct {
	ctrl   *Server
	actual ActualStateSource
}

func NewDeployer(ctrl *Server, actual ActualStateSource) *Deployer {
	return &Deployer{ctrl: ctrl, actual: actual}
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
		if r, ok := apps[name].InFlight(); ok {
			d.advance(ctx, name, r)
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
		// The release label changes the spec every time, so each release
		// recreates the containers.
		Labels: map[string]string{appLabel: app, releaseLabel: strconv.FormatUint(uint64(r.Number), 10)},
	}
	for _, name := range slices.Sorted(maps.Keys(r.Manifest.Env)) {
		spec.Env = append(spec.Env, name+"="+r.Manifest.Env[name])
	}
	if r.Manifest.Port != 0 {
		spec.Ports = []types.PortMapping{{ContainerPort: r.Manifest.Port, Protocol: "tcp"}}
	}
	return types.Workload{ID: appWorkloadID(app), Kind: types.KindContainer, Phase: types.PhasePending, Container: spec}
}

func (d *Deployer) advance(ctx context.Context, app string, r types.Release) {
	if r.Status == types.ReleasePending {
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
	if time.Now().After(r.Deadline) {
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

	case wl.Container == nil || wl.Container.Labels[releaseLabel] != desired.Container.Labels[releaseLabel]:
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

// check decides whether the workload, already at release r, is up or has
// failed.
func (d *Deployer) check(app string, r types.Release, wl types.Workload) {
	members := []types.Workload{wl}
	replicated := isReplicaParent(wl)
	if replicated {
		members = members[:0]
		for _, child := range replicaChildren(d.ctrl.peer.State(), wl) {
			if child.Container != nil && child.Container.Labels[releaseLabel] == wl.Container.Labels[releaseLabel] {
				members = append(members, child)
			}
		}
	}
	for _, m := range members {
		if m.Phase == types.PhaseFailed {
			reason := d.ctrl.placeError(m.ID)
			if reason == "" {
				reason = fmt.Sprintf("%s failed to start on node %s; see its log", m.Name(), m.NodeID)
			}
			d.finish(app, r, types.ReleaseFailed, reason)
			return
		}
	}
	actual := d.actual.AllStates()
	up := wl.Phase == types.PhaseRunning && len(members) == replicas(wl)
	for _, m := range members {
		up = up && m.Phase == types.PhaseRunning && observedHealthy(m, actual) &&
			!actual[m.NodeID].ReportedAt.Before(m.PlacedAt)
	}
	switch {
	case up:
		d.finish(app, r, types.ReleaseLive, "")
	case replicated:
		// Replicas are rolled one per reconcile cycle; don't wait for the next.
		d.ctrl.kickReconciler()
	}
}

// problem says what is known about why wl is not running.
func (d *Deployer) problem(wl types.Workload) string {
	ids := []string{wl.ID}
	if wl.ID != "" && isReplicaParent(wl) {
		children := replicaChildren(d.ctrl.peer.State(), wl)
		if len(children) < replicas(wl) {
			return fmt.Sprintf("only %d of %d replicas have a node; each needs its own", len(children), replicas(wl))
		}
		ids = slices.Sorted(maps.Keys(children))
	}
	for _, id := range ids {
		if reason := d.ctrl.placeError(id); reason != "" {
			return reason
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
	r, err := s.CreateRelease(ctx, types.AppManifest{
		Name: m.Name, Image: m.Image, Port: m.Port, Replicas: int(m.Replicas), Env: m.Env,
	}, req.Commit)
	if err != nil {
		return nil, err
	}
	kick(s.deployKick)
	return releaseToProto(r, s.peer.State().Apps[m.Name].Live), nil
}

// findRelease returns release number of app, or with number 0 the newest.
func (s *Server) findRelease(app string, number uint32) (types.Release, uint32, error) {
	a, ok := s.peer.State().Apps[app]
	if !ok {
		return types.Release{}, 0, status.Errorf(codes.NotFound, "no app %q; see the list of apps", app)
	}
	for _, r := range slices.Backward(a.Releases) {
		if number == 0 || r.Number == number {
			return r, a.Live, nil
		}
	}
	return types.Release{}, 0, status.Errorf(codes.NotFound, "app %q has no release %d", app, number)
}

func (s *Server) GetRelease(_ context.Context, req *gen.GetReleaseRequest) (*gen.Release, error) {
	r, live, err := s.findRelease(req.App, req.Number)
	if err != nil {
		return nil, err
	}
	return releaseToProto(r, live), nil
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

// setPlaceError remembers why a workload last failed to start, or forgets it
// with an empty reason. It is for messages only and is lost with the leader.
func (s *Server) setPlaceError(id, reason string) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	if reason == "" {
		delete(s.placeErrors, id)
		return
	}
	if s.placeErrors == nil {
		s.placeErrors = make(map[string]string)
	}
	s.placeErrors[id] = reason
}

func (s *Server) placeError(id string) string {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	return s.placeErrors[id]
}
