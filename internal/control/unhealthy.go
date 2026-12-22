package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	// healthGrace is how long a container has after being started before a
	// failing health check restarts it.
	healthGrace = 2 * time.Minute
	// maxRestartDelay is the most that repeated restarts are spaced out.
	maxRestartDelay = 30 * time.Minute
	// steadyAfter is how long after a restart a healthy container is
	// forgiven, so that the next failure is restarted promptly.
	steadyAfter = 10 * time.Minute
)

// restarts counts the health restarts of one workload. It is the leader's
// memory only: a new leader starts again.
type restarts struct {
	count uint32
	last  time.Time
}

// restartDelay is the least time between restart number count and the next.
func restartDelay(count uint32) time.Duration {
	if count == 0 {
		return 0
	}
	return min(maxRestartDelay, time.Minute<<min(count-1, 16))
}

// checkHealth looks at a running container's health check and restarts the
// container in place while it keeps failing, further apart each time. The
// node has already required several failures in a row.
func (r *Reconciler) checkHealth(ctx context.Context, wl types.Workload, c types.ActualContainer) {
	rec := r.restarts[wl.ID]
	switch {
	case c.Health == types.Healthy:
		if time.Since(rec.last) >= steadyAfter {
			delete(r.restarts, wl.ID)
		}
		r.ctrl.clearRetry(wl.ID)
		return
	case c.Health != types.Unhealthy:
		if rec.count == 0 {
			r.ctrl.clearRetry(wl.ID) // otherwise it is still on probation
		}
		return
	}
	if wl.Container.RestartPolicy.Effective() == types.RestartNever ||
		time.Since(wl.PlacedAt) < healthGrace || time.Since(rec.last) < restartDelay(rec.count) {
		return
	}
	// A release in progress is judged by the deployer, which rolls it back.
	if app := wl.Container.Labels[types.LabelApp]; app != "" {
		if _, busy := r.ctrl.peer.State().Apps[app].InFlight(); busy {
			return
		}
	}
	node, ok := r.ctrl.peer.State().Nodes[wl.NodeID]
	if !ok {
		return
	}

	why := fmt.Sprintf("it failed its health check (%s); restarting it", c.HealthDetail)
	slog.Info("reconciler: restarting unhealthy container", "workload", wl.ID, "node", wl.NodeID, "detail", c.HealthDetail)
	r.restarts[wl.ID] = restarts{count: rec.count + 1, last: time.Now()}
	if err := r.ctrl.restartOnNode(ctx, node.Address, node.TLSCert, wl.ID); err != nil {
		slog.Warn("reconciler: restart failed", "workload", wl.ID, "node", wl.NodeID, "err", err)
		r.ctrl.noteRetry(wl.ID, why+" failed: "+err.Error())
		return
	}
	r.ctrl.noteRetry(wl.ID, why)
	// Reports from before the restart say nothing about it, and it gets the
	// grace period again.
	wl.PlacedAt = time.Now()
	_, _ = r.ctrl.peer.UpdateWorkload(wl) // a newer write wins
}

func (s *Server) restartOnNode(ctx context.Context, addr string, certDER []byte, id string) error {
	conn, err := s.dialNode(addr, certDER)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := gen.NewNodeServiceClient(conn).RestartWorkload(ctx, &gen.RestartWorkloadRequest{WorkloadId: id})
	if err != nil {
		return err
	}
	if !resp.Accepted {
		return fmt.Errorf("agent rejected: %s", resp.Reason)
	}
	return nil
}
