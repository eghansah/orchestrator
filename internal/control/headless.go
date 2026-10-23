package control

import (
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/meshidx"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// ApplyHeadlessService creates (empty ID) or updates a headless service after
// validating its alias and target. It holds the same lock as workload
// submission, so an alias and a workload cannot claim one mesh name at once.
// Updating repoints the alias deliberately; its ID and creation time stay.
func (s *Server) ApplyHeadlessService(hs types.HeadlessService) (types.HeadlessService, error) {
	if err := s.requireLeader(); err != nil {
		return hs, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	state := s.peer.State()
	now := time.Now()
	if hs.ID == "" {
		hs.ID = newID()
		hs.CreatedAt = now
	} else {
		existing, ok := state.HeadlessServices[hs.ID]
		if !ok {
			return hs, status.Error(codes.NotFound, "headless service not found")
		}
		hs.CreatedAt = existing.CreatedAt
	}
	hs.Name = strings.TrimSpace(hs.Name)
	hs.UpdatedAt = now
	hs.Target = bindByName(state, hs.Target)
	if err := meshidx.ValidateHeadless(state, hs); err != nil {
		code := codes.InvalidArgument
		if strings.Contains(err.Error(), "already used") || strings.Contains(err.Error(), "collides") {
			code = codes.AlreadyExists
		}
		return hs, status.Error(code, err.Error())
	}
	if err := s.peer.ApplyHeadlessService(hs); err != nil {
		return hs, raftStatus(err, "apply headless service: %v", err)
	}
	return hs, nil
}

// RemoveHeadlessService deletes an alias; the workloads it pointed at are untouched.
func (s *Server) RemoveHeadlessService(id string) error {
	if err := s.requireLeader(); err != nil {
		return err
	}
	if _, ok := s.peer.State().HeadlessServices[id]; !ok {
		return status.Error(codes.NotFound, "headless service not found")
	}
	if err := s.peer.RemoveHeadlessService(id); err != nil {
		return raftStatus(err, "remove headless service: %v", err)
	}
	return nil
}

// bindByName converts an ID-bound target into a kind+name binding while its
// workload still exists. Name-bound targets are returned unchanged.
func bindByName(state internraft.ClusterState, t types.HeadlessTarget) types.HeadlessTarget {
	if t.WorkloadName != "" {
		t.WorkloadID = ""
		return t
	}
	if wl, ok := state.Workloads[t.WorkloadID]; ok && wl.GroupName == "" {
		t.WorkloadKind, t.WorkloadName, t.WorkloadID = wl.Kind, wl.Name(), ""
	}
	return t
}

// MigrateHeadlessTargets rewrites aliases saved with the legacy workload-ID
// binding to bind by kind and name. It runs on the leader and is idempotent;
// an alias whose workload is already gone keeps its ID binding (and stays
// unavailable) until it is edited.
func (s *Server) MigrateHeadlessTargets() {
	if !s.peer.IsLeader() {
		return
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	state := s.peer.State()
	for _, hs := range state.HeadlessServices {
		if hs.Target.WorkloadName != "" {
			continue
		}
		bound := bindByName(state, hs.Target)
		if bound.WorkloadName == "" {
			continue
		}
		hs.Target = bound
		if err := s.peer.ApplyHeadlessService(hs); err != nil {
			slog.Warn("migrate headless service to name binding failed", "alias", hs.Name, "err", err)
			continue
		}
		slog.Info("headless service now bound by workload name", "alias", hs.Name, "workload", bound.WorkloadName)
	}
}
