package control

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// findStack returns the top-level stack called name.
func (s *Server) findStack(name string) (types.Workload, bool) {
	for _, wl := range s.peer.State().Workloads {
		if wl.Kind == types.KindStack && wl.GroupName == "" && wl.Name() == name {
			return wl, true
		}
	}
	return types.Workload{}, false
}

// updateStack replaces the definition of the stack named like next in place.
// The workload keeps its ID, so its OpenBao secret identities, its service
// targets and its ingress rules carry on, and it stays on its node, so its
// named volumes do too. The new definition is checked before anything is
// stopped; if it fails to start, the previous one is started again.
func (s *Server) updateStack(ctx context.Context, next types.Workload) (*gen.SubmitResponse, error) {
	name := next.Name()
	if err := s.CheckNameNotOwned(name); err != nil {
		return nil, err
	}
	old, ok := s.findStack(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "there is no stack %q to update; submit it without --update to create it", name)
	}
	// Everything that can be known to be wrong without touching a node.
	if _, err := types.ComposeServices(next.Stack.ComposeYAML); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "new definition of %q is invalid, nothing was stopped: %v", name, err)
	}
	carryOver(next.Stack, old.Stack)
	return s.replaceInPlace(ctx, old, next, replaceOptions{update: true})
}

// carryOver keeps what the stack was created with for every kind of secret
// and config declaration the update does not mention, so editing the compose
// file does not detach the stack from its secrets. Naming any of a kind
// replaces all of that kind.
func carryOver(next, old *types.ComposeStackSpec) {
	if len(next.SecretRefs) == 0 {
		next.SecretRefs = old.SecretRefs
	}
	if len(next.ConfigRefs) == 0 {
		next.ConfigRefs = old.ConfigRefs
	}
	if len(next.SecretMounts) == 0 {
		next.SecretMounts = old.SecretMounts
	}
	if len(next.ConfigMounts) == 0 {
		next.ConfigMounts = old.ConfigMounts
	}
	if len(next.Secrets) == 0 {
		next.Secrets = old.Secrets
	}
	if len(next.SecretOwners) == 0 {
		next.SecretOwners = old.SecretOwners
	}
	next.InsecureRegistry = next.InsecureRegistry || old.InsecureRegistry
}
