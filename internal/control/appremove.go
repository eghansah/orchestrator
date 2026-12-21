package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// publish makes the ingress match what a release asks for.
func (d *Deployer) publish(app string, r types.Release) error {
	state := d.ctrl.peer.State()
	id := types.AppObjectID(app)
	existing, exists := state.IngressRules[id]
	if r.Manifest.Domain == "" {
		if exists {
			return d.ctrl.peer.RemoveIngress(id)
		}
		return nil
	}
	domain, err := appDomain(state, app, r.Manifest.Domain)
	if err != nil {
		return err
	}
	rule := types.IngressRule{ID: id, DomainID: domain.ID, Host: domain.Name,
		ContainerFQDN: app, ContainerPort: r.Manifest.Port, CreatedAt: time.Now()}
	if exists {
		rule.SystemPort, rule.CreatedAt = existing.SystemPort, existing.CreatedAt
		if rule == existing {
			return nil
		}
	}
	return d.ctrl.peer.ApplyIngress(rule)
}

// remove takes a removed app's objects down, one step per call, and then drops
// its record. A detached app owns nothing, so only the record goes.
func (d *Deployer) remove(ctx context.Context, name string, app types.App) {
	state := d.ctrl.peer.State()
	id := types.AppObjectID(name)
	if !app.Detached {
		if _, ok := state.IngressRules[id]; ok { // first, to stop traffic
			if err := d.ctrl.peer.RemoveIngress(id); err != nil {
				slog.Warn("deploy: remove app ingress failed", "app", name, "err", err)
			}
			return
		}
		if wl, ok := state.Workloads[id]; ok && wl.Name() == name {
			if wl.Phase != types.PhaseRemoving { // else the reconciler is retrying it
				if err := d.ctrl.removeWorkloads(ctx, removalTargets(state, wl)); err != nil {
					slog.Warn("deploy: remove app workload failed", "app", name, "err", err)
				}
			}
			return
		}
	}
	if err := d.ctrl.peer.RemoveApp(name); err != nil {
		slog.Warn("deploy: remove app record failed", "app", name, "err", err)
		return
	}
	slog.Info("deploy: app removed", "app", name)
}

// appObjects describes what belongs to an app.
func (s *Server) appObjects(name string, app types.App) []string {
	state := s.peer.State()
	id := types.AppObjectID(name)
	var out []string
	if !app.Detached {
		if rule, ok := state.IngressRules[id]; ok {
			out = append(out, "ingress rule for "+rule.Host)
		}
		if wl, ok := state.Workloads[id]; ok {
			out = append(out, fmt.Sprintf("workload %s (%s, %d instance(s))", id, wl.Name(), replicas(wl)))
		}
	}
	if state.SecretRecords[name].HasOwnSecrets() {
		out = append(out, "its secrets (moved to Deleted items, where they can be restored)")
	}
	return out
}

// RemoveApp removes an app and what it created. With dry_run it only says what
// that would be.
func (s *Server) RemoveApp(_ context.Context, req *gen.RemoveAppRequest) (*gen.AppObjectsResponse, error) {
	app, ok := s.peer.State().Apps[req.App]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no app %q; see the list of apps", req.App)
	}
	resp := &gen.AppObjectsResponse{Objects: append(s.appObjects(req.App, app),
		fmt.Sprintf("release history (%d releases)", len(app.Releases)))}
	if req.DryRun {
		return resp, nil
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	if err := s.peer.SetAppState(req.App, app.Detached, true); err != nil {
		return nil, raftStatus(err, "remove app: %v", err)
	}
	kick(s.deployKick)
	return resp, nil
}

// DetachApp stops managing an app's objects and leaves them running. It
// returns what was let go.
func (s *Server) DetachApp(_ context.Context, req *gen.DetachAppRequest) (*gen.AppObjectsResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	app, ok := s.peer.State().Apps[req.App]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no app %q; see the list of apps", req.App)
	}
	resp := &gen.AppObjectsResponse{Objects: s.appObjects(req.App, app)}
	if err := s.peer.SetAppState(req.App, true, app.Removing); err != nil {
		return nil, raftStatus(err, "detach app: %v", err)
	}
	return resp, nil
}
