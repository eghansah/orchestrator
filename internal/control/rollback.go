package control

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// restoration is a new release that runs what target ran. The image is its
// recorded digest, so nothing is looked up again.
func restoration(target types.Release) types.Release {
	now := time.Now()
	return types.Release{Manifest: target.Manifest, Image: target.Image, Commit: target.Commit,
		RollbackOf: target.Number, CreatedAt: now, UpdatedAt: now}
}

func releaseNumbered(app types.App, number uint32) (types.Release, bool) {
	i := slices.IndexFunc(app.Releases, func(r types.Release) bool { return r.Number == number })
	if i < 0 {
		return types.Release{}, false
	}
	return app.Releases[i], true
}

// willRollBack reports whether the controller is going to restore the live
// release because r failed. Only the newest release can ask for that, and a
// restoration made this way does not, so a failing one is not repeated.
func willRollBack(app types.App, r types.Release) bool {
	return r.Status == types.ReleaseFailed && r.AutoRollback && app.Live != 0 &&
		len(app.Releases) > 0 && app.Releases[len(app.Releases)-1].Number == r.Number
}

// rollBack records the restoration an app's failed release calls for. It is
// worked out from the records, so a new leader does it if the old one did not.
func (d *Deployer) rollBack(name string, app types.App) {
	if len(app.Releases) == 0 || !willRollBack(app, app.Releases[len(app.Releases)-1]) {
		return
	}
	live, ok := releaseNumbered(app, app.Live)
	if !ok {
		return
	}
	r, err := d.ctrl.peer.CreateRelease(name, restoration(live))
	if err != nil {
		slog.Warn("deploy: roll back failed", "app", name, "to", app.Live, "err", err)
		return
	}
	slog.Info("deploy: rolling back", "app", name, "release", r.Number, "restores", live.Number)
}

// rollbackTarget picks what to return to when none is named: the live release
// if something newer went wrong, otherwise the last different one that was live.
func rollbackTarget(app types.App) (types.Release, bool) {
	live, hasLive := releaseNumbered(app, app.Live)
	if !hasLive {
		return types.Release{}, false
	}
	if app.Releases[len(app.Releases)-1].Number != app.Live {
		return live, true
	}
	for _, r := range slices.Backward(app.Releases) {
		if r.Status == types.ReleaseLive && r.Number < app.Live && !sameDeployment(r, live) {
			return r, true
		}
	}
	return types.Release{}, false
}

func sameDeployment(a, b types.Release) bool {
	am, bm := a.Manifest, b.Manifest
	return a.Image == b.Image && am.Port == bm.Port && am.Health == bm.Health &&
		am.Replicas == bm.Replicas && am.Domain == bm.Domain && maps.Equal(am.Env, bm.Env) &&
		slices.Equal(am.Secrets, bm.Secrets)
}

// Rollback records a new release restoring an earlier one.
func (s *Server) Rollback(_ context.Context, req *gen.RollbackRequest) (*gen.Release, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	app, ok := s.peer.State().Apps[req.App]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no app %q; see the list of apps", req.App)
	}
	if r, busy := app.InFlight(); busy {
		return nil, status.Errorf(codes.FailedPrecondition, "app %q: release %d is still %s; cancel it first", req.App, r.Number, r.Status)
	}
	var target types.Release
	if req.Number == 0 {
		if target, ok = rollbackTarget(app); !ok {
			return nil, status.Errorf(codes.FailedPrecondition, "app %q has no earlier live release to return to", req.App)
		}
	} else {
		if target, ok = releaseNumbered(app, req.Number); !ok {
			return nil, status.Errorf(codes.NotFound, "app %q has no release %d", req.App, req.Number)
		}
		if target.Status != types.ReleaseLive {
			return nil, status.Errorf(codes.FailedPrecondition, "release %d never went live (%s); pick one that did", target.Number, target.Status)
		}
	}
	// A value may have been deleted since that release ran.
	if err := s.checkAppSecrets(target.Manifest); err != nil {
		return nil, err
	}
	next := restoration(target)
	next.AutoRollback = target.Number != app.Live
	r, err := s.peer.CreateRelease(req.App, next)
	if err != nil {
		return nil, raftStatus(err, "record rollback: %v", err)
	}
	kick(s.deployKick)
	return releaseToProto(s.peer.State().Apps[req.App], r), nil
}
