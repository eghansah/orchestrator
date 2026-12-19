package agent

import (
	"context"
	"sort"
	"strings"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultLogTail = 100
	maxLogTail     = 5000
	// maxLogBytes bounds one container's reply, so a workload with several
	// noisy containers stays under the gRPC message limit. The newest output is kept.
	maxLogBytes = 256 << 10
)

// GetContainerLogs returns recent output of the containers this node runs for
// one workload. The containers are chosen here, by the workload ID label, never
// by name from the request, so the call cannot read other containers such as
// the ingress or mesh system containers.
func (a *Agent) GetContainerLogs(ctx context.Context, req *gen.GetContainerLogsRequest) (*gen.GetContainerLogsResponse, error) {
	if req.GetWorkloadId() == "" {
		return nil, status.Error(codes.InvalidArgument, "workload_id is required")
	}
	tail := int(req.GetTail())
	if tail <= 0 {
		tail = defaultLogTail
	}
	tail = min(tail, maxLogTail)

	all, err := a.nc.ListContainers(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list containers: %v", err)
	}
	resp := &gen.GetContainerLogsResponse{}
	for _, c := range all {
		if c.WorkloadID != req.GetWorkloadId() {
			continue
		}
		service := c.ComposeService
		if service == "" {
			service = c.Name
		}
		if want := req.GetService(); want != "" && want != service && want != c.Name {
			continue
		}
		entry := &gen.NodeContainerLogs{Service: service, Container: c.Name}
		logs, err := a.nc.ContainerLogs(ctx, c.Name, tail)
		if err != nil {
			entry.Error = err.Error()
		} else {
			entry.Logs, entry.Truncated = clipLogs(logs, maxLogBytes)
		}
		resp.Containers = append(resp.Containers, entry)
	}
	sort.Slice(resp.Containers, func(i, j int) bool {
		a, b := resp.Containers[i], resp.Containers[j]
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		return a.Container < b.Container
	})
	return resp, nil
}

// clipLogs keeps the last max bytes of logs, starting at a line boundary.
func clipLogs(logs string, max int) (string, bool) {
	if len(logs) <= max {
		return logs, false
	}
	logs = logs[len(logs)-max:]
	if i := strings.IndexByte(logs, '\n'); i >= 0 && i+1 < len(logs) {
		logs = logs[i+1:]
	}
	return logs, true
}
