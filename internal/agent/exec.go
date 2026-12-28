package agent

import (
	"context"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	defaultExecTimeout = time.Minute
	// MaxExecTimeout is the longest a command may be given.
	MaxExecTimeout = 10 * time.Minute
)

// ExecTimeout is how long a command asked to run for seconds is given.
func ExecTimeout(seconds uint32) time.Duration {
	if seconds == 0 {
		return defaultExecTimeout
	}
	return min(time.Duration(seconds)*time.Second, MaxExecTimeout)
}

// ExecContainer runs a command in one of a workload's containers. As for logs,
// the container is chosen here by the workload ID label, so the call cannot
// reach other containers such as the system ones.
func (a *Agent) ExecContainer(ctx context.Context, req *gen.ExecContainerRequest) (*gen.ExecContainerResponse, error) {
	if req.GetWorkloadId() == "" || len(req.GetCommand()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "workload_id and command are required")
	}
	all, err := a.nc.ListContainers(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list containers: %v", err)
	}
	name, err := execTarget(all, req.GetWorkloadId(), req.GetService())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ExecTimeout(req.GetTimeoutSeconds()))
	defer cancel()
	res, err := a.nc.Exec(ctx, name, req.GetCommand(), req.GetStdin())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &gen.ExecContainerResponse{
		Stdout: res.Stdout, Stderr: res.Stderr, ExitCode: int32(res.ExitCode),
		Container: name, Truncated: res.Truncated,
	}, nil
}

func execTarget(all []types.ActualContainer, workloadID, service string) (string, error) {
	var names, services []string
	for _, c := range all {
		if c.WorkloadID != workloadID {
			continue
		}
		s := c.ComposeService
		if s == "" {
			s = c.Name
		}
		if service != "" && service != s && service != c.Name {
			continue
		}
		names = append(names, c.Name)
		services = append(services, s)
	}
	switch len(names) {
	case 0:
		return "", status.Error(codes.NotFound, "no such container on this node: check the service name with ctl inspect")
	case 1:
		return names[0], nil
	}
	slices.Sort(services)
	return "", status.Errorf(codes.InvalidArgument, "name one with --service: %s", strings.Join(slices.Compact(services), ", "))
}
