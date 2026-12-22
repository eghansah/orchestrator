package agent

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
)

// RestartWorkload restarts a container workload in place, for the leader to
// recover one that fails its health check. The container, and so its writable
// layer and volumes, is kept.
func (a *Agent) RestartWorkload(ctx context.Context, req *gen.RestartWorkloadRequest) (*gen.RestartWorkloadResponse, error) {
	if req.GetWorkloadId() == "" {
		return nil, status.Error(codes.InvalidArgument, "workload_id is required")
	}
	unlock := a.placeLocks.lock(req.WorkloadId)
	defer unlock()

	all, err := a.nc.ListContainers(ctx)
	if err != nil {
		return &gen.RestartWorkloadResponse{Reason: err.Error()}, nil
	}
	for _, c := range all {
		if c.WorkloadID != req.WorkloadId || c.ComposeProject != "" {
			continue
		}
		if err := a.nc.RestartContainer(ctx, c.Name); err != nil {
			return &gen.RestartWorkloadResponse{Reason: err.Error()}, nil
		}
		// Probe it afresh, so it is not still reported unhealthy from before.
		a.mu.Lock()
		delete(a.health, c.ContainerID)
		a.mu.Unlock()
		return &gen.RestartWorkloadResponse{Accepted: true}, nil
	}
	return &gen.RestartWorkloadResponse{Reason: "there is no container to restart"}, nil
}
