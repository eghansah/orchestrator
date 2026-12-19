package control

import (
	"cmp"
	"context"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/registry"
	"github.com/eghansah/orchestrator/pkg/types"
)

// CreateRelease records a release of the app in manifest, with its image pinned
// to the digest it has now. The Deployer carries it out.
func (s *Server) CreateRelease(ctx context.Context, manifest types.AppManifest, commit string) (types.Release, error) {
	if err := s.requireLeader(); err != nil {
		return types.Release{}, err
	}
	if err := manifest.Validate(); err != nil {
		return types.Release{}, status.Error(codes.InvalidArgument, err.Error())
	}
	state := s.peer.State()
	if manifest.Domain != "" {
		if _, err := appDomain(state, manifest.Name, manifest.Domain); err != nil {
			return types.Release{}, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	// Asked before the registry, to answer quickly; the state machine decides.
	if r, busy := state.Apps[manifest.Name].InFlight(); busy {
		return types.Release{}, status.Errorf(codes.FailedPrecondition, "app %q: release %d is still %s", manifest.Name, r.Number, r.Status)
	}
	image, err := s.pinImage(ctx, manifest.Image, s.ResolvedRegistries(ctx), types.RegistryTrustBundle(state.TrustedCAs))
	if err != nil {
		return types.Release{}, status.Error(codes.FailedPrecondition, err.Error())
	}
	now := time.Now()
	r, err := s.peer.CreateRelease(manifest.Name, types.Release{
		Manifest: manifest, Image: image, Commit: commit, CreatedAt: now, UpdatedAt: now,
		AutoRollback: true,
	})
	if err != nil {
		return types.Release{}, raftStatus(err, "record release: %v", err)
	}
	return r, nil
}

// pinImage is registry.PinImage, replaceable in tests.
func (s *Server) pinImage(ctx context.Context, image string, regs map[string]types.Registry, ca string) (string, error) {
	if s.pin != nil {
		return s.pin(ctx, image)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return registry.PinImage(ctx, image, regs, ca)
}

func (s *Server) ListApps(context.Context, *gen.ListAppsRequest) (*gen.ListAppsResponse, error) {
	resp := &gen.ListAppsResponse{}
	for _, app := range s.peer.State().Apps {
		a := &gen.App{Name: app.Name, CreatedAt: app.CreatedAt.Unix(), Live: app.Live}
		switch {
		case app.Removing:
			a.State = "removing"
		case app.Detached:
			a.State = "detached"
		}
		if live, ok := releaseNumbered(app, app.Live); ok {
			a.Domain = live.Manifest.Domain
		}
		if n := len(app.Releases); n > 0 {
			a.Latest = releaseToProto(app, app.Releases[n-1])
		}
		resp.Apps = append(resp.Apps, a)
	}
	slices.SortFunc(resp.Apps, func(a, b *gen.App) int { return cmp.Compare(a.Name, b.Name) })
	return resp, nil
}

func (s *Server) ListReleases(_ context.Context, req *gen.ListReleasesRequest) (*gen.ListReleasesResponse, error) {
	app, ok := s.peer.State().Apps[req.App]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no app %q; see the list of apps", req.App)
	}
	resp := &gen.ListReleasesResponse{}
	for _, r := range slices.Backward(app.Releases) {
		resp.Releases = append(resp.Releases, releaseToProto(app, r))
	}
	return resp, nil
}

func releaseToProto(app types.App, r types.Release) *gen.Release {
	return &gen.Release{
		Number: r.Number, Status: string(r.Status), Image: r.Image, Commit: r.Commit, Error: r.Error,
		CreatedAt: r.CreatedAt.Unix(), UpdatedAt: r.UpdatedAt.Unix(), Current: r.Number == app.Live,
		RollbackOf: r.RollbackOf, WillRollBack: willRollBack(app, r),
	}
}
