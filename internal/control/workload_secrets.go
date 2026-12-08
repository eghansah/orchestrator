package control

// Leader side of per-service workload secrets. See
// docs/workload-secrets-design.md.

import (
	"context"
	"errors"
	"fmt"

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
	if wl.Stack != nil {
		return status.Error(codes.Unimplemented, "per-service workload secrets are not available for stacks yet")
	}
	if err := s.workloadSecretsReady(); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}

// prepareSecrets has the node pull its images, then readies the service in
// OpenBao and mints its one-time login. Pulling first keeps a slow pull from
// outlasting the login.
func (s *Server) prepareSecrets(ctx context.Context, node gen.NodeServiceClient, wl types.Workload) (*types.SecretFetch, error) {
	if wl.Container == nil {
		return nil, errors.New("only available for containers")
	}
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

	identity, err := wl.SecretIdentity("")
	if err != nil {
		return nil, err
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
	if err := bao.EnsureWorkloadRole(ctx, identity); err != nil {
		return nil, err
	}
	var require []string
	for _, declared := range wl.Container.Secrets {
		require = append(require, declared.Name)
		if declared.EffectiveScope() != types.SecretScopeGlobal {
			continue
		}
		path, ok := globals[declared.Name]
		if !ok {
			return nil, fmt.Errorf("global secret %q not found", declared.Name)
		}
		if err := bao.CopyGlobalSecret(ctx, path, identity, declared.Name); err != nil {
			return nil, fmt.Errorf("copy global secret %q: %w", declared.Name, err)
		}
	}
	roleID, wrapToken, err := bao.WorkloadCredential(ctx, identity)
	if err != nil {
		return nil, err
	}
	mount := state.OpenBaoConfig.Mount
	if mount == "" {
		mount = "secret"
	}
	return &types.SecretFetch{
		Address:  state.OpenBaoConfig.Address,
		CABundle: types.OpenBaoTrustBundle(state.TrustedCAs),
		KVMount:  mount,
		Logins:   []types.SecretLogin{{Identity: identity, RoleID: roleID, WrapToken: wrapToken, Require: require}},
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
	bao, err := s.baoClient(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "openbao: %v", err)
	}
	if err := bao.PutWorkloadSecret(ctx, identity, req.Name, req.Value); err != nil {
		return nil, status.Errorf(codes.Internal, "write secret: %v", err)
	}
	return &gen.SetWorkloadSecretResponse{}, nil
}
