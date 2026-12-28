package control

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/apitoken"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// maxExecStdin keeps a request inside gRPC's message limit.
const maxExecStdin = 2 << 20

// ExecWorkload runs a command in a running workload, on the node that has it.
// It is not on the read-only allowlist. Every use is logged.
func (s *Server) ExecWorkload(ctx context.Context, req *gen.ExecWorkloadRequest) (*gen.ExecContainerResponse, error) {
	if len(req.GetCommand()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "a command is required")
	}
	if len(req.GetStdin()) > maxExecStdin {
		return nil, status.Errorf(codes.InvalidArgument, "stdin is limited to %d bytes", maxExecStdin)
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	wl, children, err := s.findWorkload(req.GetWorkload())
	if err != nil {
		return nil, err
	}
	for _, c := range children {
		if c.Phase == types.PhaseRunning {
			wl = c
			break
		}
	}
	if wl.Phase != types.PhaseRunning || wl.NodeID == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is not running; see ctl inspect %s", wl.Name(), wl.Name())
	}
	node, ok := s.peer.State().Nodes[wl.NodeID]
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "node %q is not in the cluster", wl.NodeID)
	}

	// Only the program is logged: arguments and stdin can hold passwords.
	audit := []any{"caller", s.caller(ctx), "workload", wl.Name(), "service", req.GetService(), "node", wl.NodeID,
		"program", req.GetCommand()[0], "arguments", len(req.GetCommand()) - 1}
	slog.Info("audit: exec requested", audit...)

	conn, err := s.dialNode(node.Address, node.TLSCert)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "cannot reach node %q: %v", wl.NodeID, err)
	}
	defer conn.Close()
	// A little longer than the node gives the command, so its answer arrives.
	ctx, cancel := context.WithTimeout(ctx, agent.ExecTimeout(req.GetTimeoutSeconds())+15*time.Second)
	defer cancel()
	resp, err := gen.NewNodeServiceClient(conn).ExecContainer(ctx, &gen.ExecContainerRequest{
		WorkloadId: wl.ID, Service: req.GetService(), Command: req.GetCommand(),
		Stdin: req.GetStdin(), TimeoutSeconds: req.GetTimeoutSeconds(),
	})
	if err != nil {
		slog.Info("audit: exec failed", append(audit, "err", err)...)
		if status.Code(err) == codes.Unimplemented {
			return nil, status.Errorf(codes.FailedPrecondition, "node %q runs an older version that cannot run commands; upgrade it", wl.NodeID)
		}
		return nil, err
	}
	slog.Info("audit: exec finished", append(audit, "exit_code", resp.ExitCode)...)
	resp.NodeId = wl.NodeID
	return resp, nil
}

// caller names who sent a request, for the log.
func (s *Server) caller(ctx context.Context) string {
	who := "cluster token or web console"
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			state := s.peer.State()
			if t, ok := apitoken.Verify(state.APITokens, state.Users, strings.TrimPrefix(vals[0], "Bearer "), time.Now()); ok {
				who = "token " + t.Name
				if t.Owner != "" {
					who += " of " + t.Owner
				}
			}
		}
	}
	if p, ok := peer.FromContext(ctx); ok {
		who += " from " + p.Addr.String()
	}
	return who
}
