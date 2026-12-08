package control

// Leader side of per-service workload secrets. See
// docs/workload-secrets-design.md.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

func hasServiceSecrets(wl types.Workload) bool {
	return (wl.Container != nil && len(wl.Container.Secrets) > 0) ||
		(wl.Stack != nil && len(wl.Stack.Secrets) > 0)
}

// workloadSecretsReady returns why this cluster cannot deliver workload
// secrets, or nil.
func (s *Server) workloadSecretsReady() error {
	state := s.peer.State()
	var cfg types.OpenBaoConfig
	if state.OpenBaoConfig != nil {
		cfg = *state.OpenBaoConfig
	}
	check := types.OpenBaoConfig.WorkloadSecretsReady
	if s.secretsReady != nil {
		check = s.secretsReady
	}
	return check(cfg, types.OpenBaoTrustBundle(state.TrustedCAs))
}

// checkSubmittedSecrets refuses a submission whose declarations could never be
// delivered.
func (s *Server) checkSubmittedSecrets(wl types.Workload) error {
	if err := types.ValidateWorkloadSecrets(wl); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if !hasServiceSecrets(wl) {
		return nil
	}
	if _, held := s.peer.State().DeletedItems[wl.SecretOwnerName()]; held {
		return status.Error(codes.FailedPrecondition, heldName(wl.SecretOwnerName()))
	}
	if err := s.workloadSecretsReady(); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}

// prepareSecrets has the node pull its images, then readies each declaring
// service in OpenBao and mints its one-time login. Pulling first keeps a slow
// pull from outlasting the logins.
func (s *Server) prepareSecrets(ctx context.Context, node gen.NodeServiceClient, wl types.Workload) (*types.SecretFetch, error) {
	if err := s.workloadSecretsReady(); err != nil {
		return nil, err
	}
	resp, err := node.PrepareWorkload(ctx, &gen.PrepareWorkloadRequest{Workload: types.WorkloadToProto(wl)})
	if status.Code(err) == codes.Unimplemented {
		return nil, errors.New("the node runs an older version that cannot deliver them; upgrade it")
	}
	if err != nil {
		return nil, fmt.Errorf("prepare node: %w", err)
	}
	if !resp.Accepted {
		return nil, fmt.Errorf("node cannot deliver them: %s", resp.Reason)
	}

	var declared []types.ServiceSecret
	switch {
	case wl.Container != nil:
		declared = wl.Container.Secrets
	case wl.Stack != nil:
		declared = wl.Stack.Secrets
	}
	byService := map[string][]types.ServiceSecret{} // "" for a container
	for _, sec := range declared {
		byService[sec.Service] = append(byService[sec.Service], sec)
	}

	state := s.peer.State()
	globals := map[string]string{} // name → OpenBao path
	for _, sec := range state.Secrets {
		globals[sec.Name] = sec.BaoPath
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return nil, err
	}
	var logins []types.SecretLogin
	for _, service := range slices.Sorted(maps.Keys(byService)) {
		identity, err := wl.SecretIdentity(service)
		if err != nil {
			return nil, err
		}
		// Recorded before OpenBao is touched, so nothing can be left there
		// that a purge does not know about.
		owner := wl.SecretOwnerName()
		globalsDeclared := map[string]types.SecretScope{}
		for _, sec := range byService[service] {
			if sec.EffectiveScope() == types.SecretScopeGlobal {
				globalsDeclared[sec.Name] = types.SecretScopeGlobal
			}
		}
		if err := s.recordSecrets(owner, service, globalsDeclared); err != nil {
			return nil, err
		}
		if err := bao.EnsureWorkloadRole(ctx, identity); err != nil {
			return nil, err
		}
		if err := s.dropStaleCopies(ctx, bao, owner, service, identity, globalsDeclared); err != nil {
			return nil, err
		}
		login := types.SecretLogin{Service: service, Identity: identity}
		for _, sec := range byService[service] {
			login.Require = append(login.Require, sec.Name)
			if sec.EffectiveScope() != types.SecretScopeGlobal {
				continue
			}
			path, ok := globals[sec.Name]
			if !ok {
				return nil, fmt.Errorf("global secret %q not found", sec.Name)
			}
			if err := bao.CopyGlobalSecret(ctx, path, identity, sec.Name); err != nil {
				return nil, fmt.Errorf("copy global secret %q: %w", sec.Name, err)
			}
		}
		logins = append(logins, login)
	}
	// Minted last, so the copies above do not eat into their lifetime.
	for i := range logins {
		logins[i].RoleID, logins[i].WrapToken, err = bao.WorkloadCredential(ctx, logins[i].Identity)
		if err != nil {
			return nil, err
		}
	}
	mount := state.OpenBaoConfig.Mount
	if mount == "" {
		mount = "secret"
	}
	return &types.SecretFetch{
		Address:  state.OpenBaoConfig.Address,
		CABundle: types.OpenBaoTrustBundle(state.TrustedCAs),
		KVMount:  mount,
		Logins:   logins,
	}, nil
}

// SetWorkloadSecret writes one of a service's own secrets to OpenBao. It does
// not require the workload to exist yet.
func (s *Server) SetWorkloadSecret(ctx context.Context, req *gen.SetWorkloadSecretRequest) (*gen.SetWorkloadSecretResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	identity, err := types.ServiceIdentity(req.Workload, req.Service)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if !types.ValidSecretName(req.Name) || req.Value == "" {
		return nil, status.Error(codes.InvalidArgument, "a valid secret name and a value are required")
	}
	if err := s.workloadSecretsReady(); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	// A deployed workload keeps its secrets writable even if its definition
	// has been deleted; otherwise a held name takes no new values.
	state := s.peer.State()
	if _, held := state.DeletedItems[req.Workload]; held && !deployed(state, req.Workload) {
		return nil, status.Error(codes.FailedPrecondition, heldName(req.Workload))
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "openbao: %v", err)
	}
	if err := s.recordSecrets(req.Workload, req.Service, map[string]types.SecretScope{req.Name: types.SecretScopeWorkload}); err != nil {
		return nil, raftStatus(err, "record secret: %v", err)
	}
	if err := bao.PutWorkloadSecret(ctx, identity, req.Name, req.Value); err != nil {
		return nil, status.Errorf(codes.Internal, "write secret: %v", err)
	}
	return &gen.SetWorkloadSecretResponse{}, nil
}
