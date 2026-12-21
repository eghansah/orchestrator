package control

// What happens to definitions and workload secrets when things are deleted.
// See docs/workload-secrets-design.md.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/baoclient"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func heldName(name string) string {
	return fmt.Sprintf("the secrets of %q are in Deleted items; restore them first (ctl deleted restore %s), or choose another name", name, name)
}

// deployed reports whether any workload keeps its secrets under name.
func deployed(state internraft.ClusterState, name string) bool {
	for _, wl := range state.Workloads {
		if wl.SecretOwnerName() == name {
			return true
		}
	}
	return false
}

// recordSecrets notes names about to be written, skipping the Raft write when
// they are already noted.
func (s *Server) recordSecrets(workload, service string, secrets map[string]types.SecretScope) error {
	known, ok := s.peer.State().SecretRecords[workload].Services[service]
	if ok && !slices.ContainsFunc(slices.Collect(maps.Keys(secrets)), func(n string) bool { return known[n] != secrets[n] }) {
		return nil
	}
	return s.peer.RecordSecrets(workload, service, secrets)
}

// dropStaleCopies removes copies of global secrets that this start does not
// declare: the fetcher writes everything on the path.
func (s *Server) dropStaleCopies(ctx context.Context, bao *baoclient.Client, workload, service, identity string, declared map[string]types.SecretScope) error {
	var stale []string
	for name, scope := range s.peer.State().SecretRecords[workload].Services[service] {
		if scope == types.SecretScopeGlobal && declared[name] == "" {
			stale = append(stale, name)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	for _, name := range stale {
		if err := bao.DeleteWorkloadSecret(ctx, identity, name); err != nil {
			return fmt.Errorf("remove old copy of %q: %w", name, err)
		}
	}
	return s.peer.ForgetSecrets(workload, service, stale)
}

// keepRemovedSecrets runs before a removed workload's record is dropped. With
// no definition to hold them, its own secrets move to Deleted items. If it
// only had copies of global secrets, they are deleted now.
func (s *Server) keepRemovedSecrets(ctx context.Context, wl types.Workload) error {
	if wl.GroupName != "" {
		return nil // replicas share their parent's secrets
	}
	state := s.peer.State()
	name := wl.SecretOwnerName()
	record, ok := state.SecretRecords[name]
	if !ok {
		return nil
	}
	// An app keeps its secrets, as a definition does: it replaces its own
	// workload when going between one instance and several.
	if app, ok := state.Apps[name]; ok && !app.Removing && !app.Detached && wl.ID == types.AppObjectID(name) {
		return nil
	}
	for _, t := range state.Templates {
		if t.Name == name {
			return nil
		}
	}
	for _, other := range state.Workloads {
		if other.ID != wl.ID && other.Phase != types.PhaseRemoving && other.SecretOwnerName() == name {
			return nil
		}
	}
	if _, held := state.DeletedItems[name]; held {
		return nil
	}
	if record.HasOwnSecrets() {
		return s.peer.AddDeletedItem(types.DeletedItem{Name: name, DeletedAt: time.Now()})
	}
	// Nothing here is irreplaceable, so a failure does not block the removal.
	if err := s.destroySecrets(ctx, record); err != nil {
		slog.Warn("control: could not clean up a removed workload's secret copies", "workload", name, "err", err)
		return nil
	}
	return s.peer.RemoveSecretRecord(name)
}

// destroySecrets deletes everything a record lists, and each service's role.
func (s *Server) destroySecrets(ctx context.Context, record types.SecretRecord) error {
	if len(record.Services) == 0 {
		return nil
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for service, secrets := range record.Services {
		identity, err := types.ServiceIdentity(record.Name, service)
		if err != nil {
			return err
		}
		for name := range secrets {
			if err := bao.DeleteWorkloadSecret(ctx, identity, name); err != nil {
				errs = append(errs, err)
			}
		}
		if err := bao.DeleteWorkloadRole(ctx, identity); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// purgeDueItems permanently deletes items whose retention has passed. One
// whose name is still deployed waits. Failures are retried next time.
func (s *Server) purgeDueItems(ctx context.Context, now time.Time) {
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	state := s.peer.State()
	for name, item := range state.DeletedItems {
		if item.PurgeAt.IsZero() || now.Before(item.PurgeAt) || deployed(state, name) {
			continue
		}
		err := s.destroySecrets(ctx, state.SecretRecords[name])
		if err == nil {
			err = s.peer.PurgeDeletedItem(name)
		}
		if err != nil {
			if time.Since(s.purgeWarnedAt) >= time.Minute {
				slog.Warn("control: purge of deleted item failed; retrying", "name", name, "err", err)
				s.purgeWarnedAt = time.Now()
			}
			continue
		}
		slog.Info("control: deleted item purged", "name", name)
	}
}

// ListDeletedItems is read-only and answers on any node.
func (s *Server) ListDeletedItems(_ context.Context, _ *gen.ListDeletedItemsRequest) (*gen.ListDeletedItemsResponse, error) {
	state := s.peer.State()
	resp := &gen.ListDeletedItemsResponse{}
	for _, name := range slices.Sorted(maps.Keys(state.DeletedItems)) {
		item := state.DeletedItems[name]
		out := &gen.DeletedItem{Name: name, Definition: item.Template != nil, DeletedAt: item.DeletedAt.Unix()}
		if !item.PurgeAt.IsZero() {
			out.PurgeAt = item.PurgeAt.Unix()
		}
		for service, secrets := range state.SecretRecords[name].Services {
			for secret, scope := range secrets {
				if scope != types.SecretScopeWorkload {
					continue
				}
				if service != "" {
					secret = service + ":" + secret
				}
				out.Secrets = append(out.Secrets, secret)
			}
		}
		slices.Sort(out.Secrets)
		resp.Items = append(resp.Items, out)
	}
	return resp, nil
}

func (s *Server) RestoreDeletedItem(_ context.Context, req *gen.RestoreDeletedItemRequest) (*gen.RestoreDeletedItemResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	if err := s.checkDeletedItem(req.Name); err != nil {
		return nil, err
	}
	if err := s.peer.RestoreDeletedItem(req.Name); err != nil {
		return nil, raftStatus(err, "restore: %v", err)
	}
	return &gen.RestoreDeletedItemResponse{}, nil
}

func (s *Server) DeleteDeletedItem(_ context.Context, req *gen.DeleteDeletedItemRequest) (*gen.DeleteDeletedItemResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	s.lifetimeMu.Lock()
	defer s.lifetimeMu.Unlock()
	if err := s.checkDeletedItem(req.Name); err != nil {
		return nil, err
	}
	if err := s.peer.SchedulePurge(req.Name, time.Now().Add(types.DeletedItemRetention)); err != nil {
		return nil, raftStatus(err, "delete: %v", err)
	}
	return &gen.DeleteDeletedItemResponse{PurgeAt: s.peer.State().DeletedItems[req.Name].PurgeAt.Unix()}, nil
}

func (s *Server) checkDeletedItem(name string) error {
	if strings.TrimSpace(name) == "" {
		return status.Error(codes.InvalidArgument, "name is required")
	}
	if _, ok := s.peer.State().DeletedItems[name]; !ok {
		return status.Errorf(codes.NotFound, "%q is not in Deleted items", name)
	}
	return nil
}
