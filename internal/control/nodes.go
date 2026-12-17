package control

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// RemoveNode takes nodes out of the cluster. It refuses while workloads are
// assigned to them: a removed node is treated as lost, so the reconciler may
// start them elsewhere while the node still runs them.
func (s *Server) RemoveNode(_ context.Context, req *gen.RemoveNodeRequest) (*gen.RemoveNodeResponse, error) {
	if len(req.NodeIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "node_ids is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	refuse := func(format string, args ...any) (*gen.RemoveNodeResponse, error) {
		return &gen.RemoveNodeResponse{Reason: fmt.Sprintf(format, args...)}, nil
	}
	for _, id := range req.NodeIds {
		if id == s.nodeID {
			return refuse("%s is the leader; stop it so another node takes over, then remove it", id)
		}
		if !s.peer.IsMember(id) {
			return refuse("node %s not found", id)
		}
	}
	if !req.Force {
		var assigned []string
		for _, wl := range s.peer.State().Workloads {
			if slices.Contains(req.NodeIds, wl.NodeID) {
				assigned = append(assigned, wl.Name()+" ("+wl.ID+")")
			}
		}
		if len(assigned) > 0 {
			slices.Sort(assigned)
			return refuse("workloads are still assigned there: %s; remove them first, or use force", strings.Join(assigned, ", "))
		}
	}
	if err := s.peer.RemoveNodes(req.NodeIds, time.Now()); err != nil {
		return nil, raftStatus(err, "remove node: %v", err)
	}
	slog.Warn("control: nodes removed from the cluster", "nodes", req.NodeIds, "force", req.Force)
	return &gen.RemoveNodeResponse{Accepted: true}, nil
}
