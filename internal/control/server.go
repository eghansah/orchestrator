package control

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/baoclient"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/internal/nettroubleshoot"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Server implements ControlServiceServer. All mutating RPCs require the node
// to be the current Raft leader; reads are served from local FSM state.
// RunNetworkTroubleshoot is the one exception — it's node-local diagnostics,
// not a Raft mutation, and always runs on whichever node receives it.
type Server struct {
	selfDial string // see DialSelfAt
	gen.UnimplementedControlServiceServer
	peer         *internraft.Peer
	nodeID       string
	grpcAddr     string // this node's own gRPC address
	ownCert      tls.Certificate
	bao          *baoclient.Session // caches/renews the OpenBao AppRole login (no-op for static-token configs)
	agent        *agent.Agent
	dataDir      string       // for persisting RunNetworkTroubleshoot's report log
	probes       doctorProbes // network operations of RunDoctor; zero means real ones; tests replace them
	nettestImage string       // e.g. "127.0.0.1:PORT/nettest:v1.2.3"; empty if not embedded

	// submitMu serializes the mesh name check with the first Raft write of a
	// new submission, so two concurrent submissions on this leader cannot both
	// pass the check. The FSM deliberately does not enforce it: replaying an
	// older log under a new rule would silently drop workloads that already
	// exist, and pre-upgrade followers would not apply the same rule.
	submitMu sync.Mutex

	// pin replaces the registry lookup of a release's image; tests set it.
	pin func(context.Context, string) (string, error)

	// minRunning is appMinRunning; tests shorten it.
	minRunning time.Duration

	deployKick    chan struct{}   // a release was recorded
	reconcileKick chan struct{}   // the desired state changed
	placeErrors   map[string]note // why workloads last failed to start; guarded by placingMu
	retries       map[string]note // why the reconciler last re-placed a running workload; guarded by placingMu
	drainBlocks   map[string]string

	// actualStates replaces the agent's view of every node's report; tests set it.
	actualStates func() map[string]types.ActualWorkloadState

	// placing holds the IDs of workloads with a PlaceWorkload RPC in flight
	// from this leader, so the reconciler does not re-place a workload whose
	// placement is merely slow (e.g. pulling an image).
	placingMu sync.Mutex
	placing   map[string]bool

	// cronScheduler is set post-construction via SetCronScheduler once both
	// Server and CronScheduler exist (CronScheduler's constructor needs the
	// Server itself, so it can't be a New() parameter without a circular
	// dependency). RunCronJobNow uses it to claim+execute outside the
	// regular schedule.
	cronScheduler *CronScheduler

	// secretsReady replaces OpenBaoConfig.WorkloadSecretsReady in tests,
	// whose OpenBao stand-in listens on loopback.
	secretsReady func(types.OpenBaoConfig, string) error

	// lifetimeMu keeps purging, restoring and writing secrets apart.
	lifetimeMu    sync.Mutex
	purgeWarnedAt time.Time
}

// SetCronScheduler wires up the running CronScheduler so RunCronJobNow can
// reuse its claim/execute path. Must be called once, after both Server and
// CronScheduler are constructed, before any RunCronJobNow RPCs arrive.
func (s *Server) SetCronScheduler(cs *CronScheduler) {
	s.cronScheduler = cs
}

func New(peer *internraft.Peer, nodeID, grpcAddr string, ownCert tls.Certificate, ag *agent.Agent, dataDir, nettestImage string) *Server {
	return &Server{
		minRunning:    appMinRunning,
		deployKick:    make(chan struct{}, 1),
		reconcileKick: make(chan struct{}, 1),
		peer:          peer, nodeID: nodeID, grpcAddr: grpcAddr, ownCert: ownCert, bao: &baoclient.Session{},
		agent: ag, dataDir: dataDir, nettestImage: nettestImage,
	}
}

// DialSelfAt sets where the leader reaches its own node service, for a node
// listening on every interface.
func (s *Server) DialSelfAt(addr string) { s.selfDial = addr }

// baoClient returns a baoclient.Client configured from the current Raft state,
// or an error when OpenBao has not been configured yet. Only the current
// Raft leader ever reaches this (every call site is leader-gated), so AppRole
// login/renewal via s.bao only ever happens on the leader.
func (s *Server) baoClient(ctx context.Context) (*baoclient.Client, error) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		return nil, fmt.Errorf("OpenBao is not configured — set an address via the Secrets page or ctl")
	}
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	return s.bao.Client(ctx, *cfg, caBundle)
}

// BaoClient exposes baoClient to callers outside this package (e.g. the web
// UI) that need direct OpenBao access, so AppRole session/renewal logic
// lives in exactly one place instead of being duplicated per caller.
func (s *Server) BaoClient(ctx context.Context) (*baoclient.Client, error) {
	return s.baoClient(ctx)
}

// BaoSession exposes the underlying AppRole session for callers (e.g. the web
// UI) that need to validate a not-yet-persisted OpenBaoConfig — such as
// testing a new config before SetOpenBaoConfig commits it to Raft.
func (s *Server) BaoSession() *baoclient.Session {
	return s.bao
}

// DataDir exposes this node's data directory to callers outside this package
// (e.g. the web UI) that need to persist their own artifacts alongside it,
// such as the network troubleshooter's report log.
func (s *Server) DataDir() string {
	return s.dataDir
}

// NettestImage exposes the network troubleshooter's connectivity-probe image
// reference (e.g. "127.0.0.1:PORT/nettest:v1.2.3") to callers outside this
// package. Empty if this node's orchestrator build has no embedded nettest
// image.
func (s *Server) NettestImage() string {
	return s.nettestImage
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%x", b)
}

func (s *Server) requireLeader() error {
	if !s.peer.IsLeader() {
		return status.Error(codes.FailedPrecondition, "not the leader")
	}
	return nil
}

// ── Submit ────────────────────────────────────────────────────────────────────

func (s *Server) SubmitContainer(ctx context.Context, req *gen.SubmitContainerRequest) (*gen.SubmitResponse, error) {
	if req.Spec == nil {
		return nil, status.Error(codes.InvalidArgument, "spec is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	spec := types.ContainerSpecFromProto(req.Spec)
	if err := spec.RestartPolicy.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if spec.Namespace == "" {
		spec.Namespace = "orchestrator"
	}
	wl := types.Workload{
		ID:        newID(),
		Kind:      types.KindContainer,
		Container: &spec,
		Phase:     types.PhasePending,
		CreatedAt: time.Now(),
	}
	return s.scheduleAndPlace(ctx, wl)
}

func (s *Server) SubmitStack(ctx context.Context, req *gen.SubmitStackRequest) (*gen.SubmitResponse, error) {
	if req.Spec == nil {
		return nil, status.Error(codes.InvalidArgument, "spec is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	spec := types.ComposeStackSpecFromProto(req.Spec)
	wl := types.Workload{
		ID:        newID(),
		Kind:      types.KindStack,
		Stack:     &spec,
		Phase:     types.PhasePending,
		CreatedAt: time.Now(),
	}
	if req.Update {
		return s.updateStack(ctx, wl)
	}
	if existing, ok := s.findStack(spec.Name); ok {
		return nil, status.Errorf(codes.AlreadyExists,
			"stack %q already exists (workload %s); to change its definition in place, keeping its node, secrets and volumes, submit it again with --update",
			spec.Name, existing.ID)
	}
	return s.scheduleAndPlace(ctx, wl)
}

// scheduleAndPlace picks a node, commits to Raft, then calls PlaceWorkload on the agent.
func (s *Server) scheduleAndPlace(ctx context.Context, wl types.Workload) (*gen.SubmitResponse, error) {
	if err := checkSubmittedPorts(wl); err != nil {
		return nil, err
	}
	if err := checkResources(wl); err != nil {
		return nil, err
	}
	if err := s.checkSubmittedSecrets(wl); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	if err := meshidx.NameConflict(s.peer.State(), wl); err != nil {
		s.submitMu.Unlock()
		return nil, status.Error(codes.AlreadyExists, err.Error())
	}
	// Replica parents are templates for the reconciler. Persist them as pending
	// so tryFanOut creates the actual instances; placing the parent itself would
	// produce one extra container and makes export/import non-round-trippable.
	if replicas(wl) > 1 {
		wl.Phase = types.PhasePending
		_, err := s.peer.CreateWorkload(wl)
		s.submitMu.Unlock()
		if err != nil {
			return nil, raftStatus(err, "apply workload: %v", err)
		}
		return &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: true}, nil
	}
	nodeID, nodeAddr, nodeCert, err := s.pickNodeFor(wl, nil)
	if err != nil {
		s.submitMu.Unlock()
		return &gen.SubmitResponse{Accepted: false, Reason: err.Error()}, nil
	}

	wl.NodeID = nodeID
	wl.Phase = types.PhaseScheduled
	wl.ScheduledAt = time.Now()
	wl, err = s.peer.CreateWorkload(wl)
	s.submitMu.Unlock()
	if err != nil {
		return nil, raftStatus(err, "apply workload: %v", err)
	}
	return s.placeStored(ctx, wl, nodeAddr, nodeCert)
}

// placeStored starts a workload already written as scheduled on the node at
// nodeAddr, and records the outcome.
func (s *Server) placeStored(ctx context.Context, wl types.Workload, nodeAddr string, nodeCert []byte) (*gen.SubmitResponse, error) {
	// Build a placement copy with config refs resolved into env vars first —
	// this is a pure Raft-state lookup, so it must succeed independent of
	// OpenBao's availability, unlike the secret resolution below.
	placed, err := s.resolveConfigRefs(wl)
	if err != nil {
		s.setPlaceError(wl.ID, "resolve config: "+err.Error())
		wl.Phase = types.PhaseFailed
		_, _ = s.peer.UpdateWorkload(wl) // a newer write wins
		// The ID is returned because the workload stays and will be retried.
		return &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: false, Reason: "resolve config: " + err.Error()}, nil
	}

	// Then resolve secret refs into env vars. The original workload in Raft
	// retains only the refs, never the values.
	placed, err = s.resolveSecrets(ctx, placed)
	if err != nil {
		s.setPlaceError(wl.ID, "resolve secrets: "+err.Error())
		wl.Phase = types.PhaseFailed
		_, _ = s.peer.UpdateWorkload(wl) // a newer write wins
		// The ID is returned because the workload stays and will be retried.
		return &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: false, Reason: "resolve secrets: " + err.Error()}, nil
	}
	placed.SpecHash = types.SpecHash(wl)

	if err := s.placeOnNode(ctx, nodeAddr, nodeCert, placed); err != nil {
		s.setPlaceError(wl.ID, redactSecrets(err.Error(), secretValues(wl, placed)))
		// Mark failed in Raft — the agent never ran it.
		wl.Phase = types.PhaseFailed
		_, _ = s.peer.UpdateWorkload(wl) // a newer write wins
		// The ID is returned because the workload stays and will be retried.
		return &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: false, Reason: err.Error()}, nil
	}

	s.setPlaceError(wl.ID, "")
	wl.Phase = types.PhaseRunning
	wl.PlacedAt = time.Now()
	_, _ = s.peer.UpdateWorkload(wl) // a newer write wins; the reconciler follows it
	return &gen.SubmitResponse{WorkloadId: wl.ID, Accepted: true}, nil
}

// resolveConfigRefs returns a shallow copy of wl with ConfigRefs resolved into
// Env entries by looking up plaintext values already held in Raft state. No
// external client is involved, so this always succeeds regardless of whether
// OpenBao is configured or reachable.
func (s *Server) resolveConfigRefs(wl types.Workload) (types.Workload, error) {
	state := s.peer.State()

	resolveRefs := func(refs map[string]string, env []string) ([]string, error) {
		if len(refs) == 0 {
			return env, nil
		}
		out := make([]string, len(env))
		copy(out, env)
		for envVar, configName := range refs {
			var found *types.ConfigValue
			for _, cv := range state.ConfigValues {
				if cv.Name == configName {
					found = &cv
					break
				}
			}
			if found == nil {
				return nil, fmt.Errorf("config value %q not found", configName)
			}
			out = append(out, envVar+"="+found.Value)
		}
		return out, nil
	}

	if wl.Container != nil {
		specCopy := *wl.Container
		resolved, err := resolveRefs(specCopy.ConfigRefs, specCopy.Env)
		if err != nil {
			return wl, err
		}
		specCopy.Env = resolved
		wl.Container = &specCopy
		for _, v := range specCopy.Volumes {
			if v.EffectiveType() != types.VolumeTypeConfig {
				continue
			}
			var found *types.ConfigValue
			for _, cv := range state.ConfigValues {
				if cv.Name == v.Source {
					found = &cv
					break
				}
			}
			if found == nil {
				return wl, fmt.Errorf("config value %q not found", v.Source)
			}
			target := v.Target
			if target == "" {
				target = "/run/configs/" + v.Source
			}
			mode := v.Mode
			if mode == 0 {
				mode = 0400
			}
			wl.ResolvedSecretFiles = append(wl.ResolvedSecretFiles, types.ResolvedSecretFile{Name: v.Source, Target: target, Mode: mode, Plaintext: found.Value, IsConfig: true})
		}
	}
	if wl.Stack != nil {
		specCopy := *wl.Stack
		resolved, err := resolveRefs(specCopy.ConfigRefs, specCopy.ResolvedEnv)
		if err != nil {
			return wl, err
		}
		specCopy.ResolvedEnv = resolved
		wl.Stack = &specCopy
		for _, m := range specCopy.ConfigMounts {
			var found *types.ConfigValue
			for _, cv := range state.ConfigValues {
				if cv.Name == m.ConfigName {
					found = &cv
					break
				}
			}
			if found == nil {
				return wl, fmt.Errorf("config value %q not found", m.ConfigName)
			}
			target := m.Target
			if target == "" {
				target = "/run/configs/" + m.ConfigName
			}
			mode := m.Mode
			if mode == 0 {
				mode = 0400
			}
			wl.ResolvedSecretFiles = append(wl.ResolvedSecretFiles, types.ResolvedSecretFile{Name: m.ConfigName, Target: target, Mode: mode, Service: m.Service, Plaintext: found.Value, IsConfig: true})
		}
	}
	return wl, nil
}

// resolveSecrets returns a shallow copy of wl with SecretRefs resolved into
// Env entries by fetching plaintext values from OpenBao.
func (s *Server) resolveSecrets(ctx context.Context, wl types.Workload) (types.Workload, error) {
	state := s.peer.State()

	usesSecretVolumes := func() bool {
		if wl.Container != nil {
			for _, v := range wl.Container.Volumes {
				if v.EffectiveType() == types.VolumeTypeSecret {
					return true
				}
			}
		}
		if wl.Stack != nil && len(wl.Stack.SecretMounts) > 0 {
			return true
		}
		return false
	}

	bao, err := s.baoClient(ctx)
	if err != nil {
		// No secret refs/mounts = no problem; the error only matters if any exist.
		if wl.Container != nil && len(wl.Container.SecretRefs) > 0 {
			return wl, err
		}
		if wl.Stack != nil && len(wl.Stack.SecretRefs) > 0 {
			return wl, err
		}
		if usesSecretVolumes() {
			return wl, err
		}
		return wl, nil
	}

	resolveRefs := func(refs map[string]string, env []string) ([]string, error) {
		if len(refs) == 0 {
			return env, nil
		}
		out := make([]string, len(env))
		copy(out, env)
		for envVar, secretName := range refs {
			var found *types.Secret
			for _, sec := range state.Secrets {
				if sec.Name == secretName {
					found = &sec
					break
				}
			}
			if found == nil {
				return nil, fmt.Errorf("secret %q not found", secretName)
			}
			plaintext, err := bao.Read(ctx, found.BaoPath)
			if err != nil {
				return nil, fmt.Errorf("fetch secret %q from OpenBao: %w", secretName, err)
			}
			out = append(out, envVar+"="+plaintext)
		}
		return out, nil
	}

	if wl.Container != nil {
		specCopy := *wl.Container
		resolved, err := resolveRefs(specCopy.SecretRefs, specCopy.Env)
		if err != nil {
			return wl, err
		}
		specCopy.Env = resolved
		wl.Container = &specCopy
	}
	if wl.Stack != nil {
		specCopy := *wl.Stack
		resolved, err := resolveRefs(specCopy.SecretRefs, specCopy.ResolvedEnv)
		if err != nil {
			return wl, err
		}
		specCopy.ResolvedEnv = resolved
		wl.Stack = &specCopy
	}

	resolveFile := func(secretName, target string, mode uint32, service string) (types.ResolvedSecretFile, error) {
		var found *types.Secret
		for _, sec := range state.Secrets {
			if sec.Name == secretName {
				found = &sec
				break
			}
		}
		if found == nil {
			return types.ResolvedSecretFile{}, fmt.Errorf("secret %q not found", secretName)
		}
		plaintext, err := bao.Read(ctx, found.BaoPath)
		if err != nil {
			return types.ResolvedSecretFile{}, fmt.Errorf("fetch secret %q from OpenBao: %w", secretName, err)
		}
		if target == "" {
			target = "/run/secrets/" + secretName
		}
		if mode == 0 {
			mode = 0400
		}
		return types.ResolvedSecretFile{Name: secretName, Target: target, Mode: mode, Service: service, Plaintext: plaintext}, nil
	}

	if wl.Container != nil {
		for _, v := range wl.Container.Volumes {
			if v.EffectiveType() != types.VolumeTypeSecret {
				continue
			}
			rf, err := resolveFile(v.Source, v.Target, v.Mode, "")
			if err != nil {
				return wl, err
			}
			wl.ResolvedSecretFiles = append(wl.ResolvedSecretFiles, rf)
		}
	}
	if wl.Stack != nil {
		for _, m := range wl.Stack.SecretMounts {
			rf, err := resolveFile(m.SecretName, m.Target, m.Mode, m.Service)
			if err != nil {
				return wl, err
			}
			wl.ResolvedSecretFiles = append(wl.ResolvedSecretFiles, rf)
		}
	}
	return wl, nil
}

// ── Remove ────────────────────────────────────────────────────────────────────

func (s *Server) RemoveWorkload(ctx context.Context, req *gen.RemoveWorkloadRequest) (*gen.RemoveWorkloadResponse, error) {
	if req.WorkloadId == "" {
		return nil, status.Error(codes.InvalidArgument, "workload_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}

	state := s.peer.State()
	wl, ok := state.Workloads[req.WorkloadId]
	if !ok {
		return &gen.RemoveWorkloadResponse{Accepted: true}, nil // idempotent
	}
	if app := workloadOwner(state, wl); app != "" {
		return nil, ownedError("this workload", app)
	}

	targets := removalTargets(state, wl)
	if req.KeepVolumes {
		// Recorded before the teardown starts: one that fails is retried from the
		// record by the reconciler, which would otherwise delete the volumes.
		for i, t := range targets {
			kept, err := s.recordKeepVolumes(t)
			if err != nil {
				return nil, status.Errorf(codes.Unavailable, "record keep-volumes on %s: %v", t.ID, err)
			}
			targets[i] = kept
		}
	}
	if err := s.removeWorkloads(ctx, targets); err != nil {
		return &gen.RemoveWorkloadResponse{Accepted: false, Reason: err.Error() + " (the workload is marked removing; the reconciler retries the teardown)"}, nil
	}
	return &gen.RemoveWorkloadResponse{Accepted: true}, nil
}

// recordKeepVolumes stores that t's volumes are kept when it is removed. A
// workload already being removed keeps its phase.
func (s *Server) recordKeepVolumes(t types.Workload) (types.Workload, error) {
	var err error
	for range 5 {
		if current, ok := s.peer.State().Workloads[t.ID]; ok {
			t = current
		}
		if t.KeepVolumes {
			return t, nil
		}
		t.KeepVolumes = true
		var written types.Workload
		if written, err = s.peer.UpdateWorkload(t); err == nil {
			return written, nil
		}
		if !errors.Is(err, internraft.ErrStaleWorkload) {
			break
		}
	}
	return t, err
}

// removalTargets returns wl followed by, for a replica parent, its children.
// The parent comes first so it is marked removing before the reconciler
// could recreate a torn-down child, and its record is dropped last.
func removalTargets(state internraft.ClusterState, wl types.Workload) []types.Workload {
	targets := []types.Workload{wl}
	if isReplicaParent(wl) {
		for _, child := range replicaChildren(state, wl) {
			targets = append(targets, child)
		}
	}
	return targets
}

// removeWorkloads marks every target PhaseRemoving, then tears each one down
// on its node and drops its record. A record stays (still removing) until its
// teardown succeeds, so a failure is retried by the reconciler rather than
// leaving runtime objects nothing tracks. A target whose node has left the
// cluster has no reachable runtime and is dropped without teardown.
func (s *Server) removeWorkloads(ctx context.Context, targets []types.Workload) error {
	for i, t := range targets {
		if t.Phase == types.PhaseRemoving {
			continue
		}
		marked, err := s.markRemoving(t)
		if err != nil {
			return fmt.Errorf("mark %s removing: %w", t.ID, err)
		}
		targets[i] = marked
	}
	state := s.peer.State()
	var firstErr error
	// Reverse order: children before their parent.
	for i := len(targets) - 1; i >= 0; i-- {
		t := targets[i]
		if t.NodeID != "" {
			n, ok := state.Nodes[t.NodeID]
			if ok {
				if err := s.removeFromNode(ctx, n.Address, n.TLSCert, t); err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("remove %s from node %s: %w", t.ID, t.NodeID, err)
					}
					continue
				}
			} else {
				slog.Warn("control: dropping removed workload whose node left the cluster", "workload", t.ID, "node", t.NodeID)
			}
		}
		if i == 0 && firstErr != nil {
			break // keep the parent while any child remains
		}
		if err := s.keepRemovedSecrets(ctx, t); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("keep secrets of %s: %w", t.ID, err)
			}
			continue // the record stays, so this is retried
		}
		if err := s.peer.RemoveWorkload(t.ID); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("remove %s from raft: %w", t.ID, err)
		}
	}
	return firstErr
}

// ── Queries ───────────────────────────────────────────────────────────────────

func (s *Server) ListWorkloads(_ context.Context, req *gen.ListWorkloadsRequest) (*gen.ListWorkloadsResponse, error) {
	state := s.peer.State()
	var out []*gen.Workload
	for _, wl := range state.Workloads {
		if len(req.Phases) > 0 && !phaseIn(wl.Phase, req.Phases) {
			continue
		}
		out = append(out, types.WorkloadToProto(wl))
	}
	return &gen.ListWorkloadsResponse{Workloads: out}, nil
}

func (s *Server) ListNodes(_ context.Context, _ *gen.ListNodesRequest) (*gen.ListNodesResponse, error) {
	state := s.peer.State()
	used := reserved(state)
	var out []*gen.Node
	for _, n := range state.Nodes {
		out = append(out, nodeWithReserved(n, used))
	}
	return &gen.ListNodesResponse{Nodes: out}, nil
}

func (s *Server) DrainNode(_ context.Context, req *gen.DrainNodeRequest) (*gen.DrainNodeResponse, error) {
	if req.NodeId == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	n, ok := state.Nodes[req.NodeId]
	if !ok {
		return &gen.DrainNodeResponse{Accepted: false, Reason: "node not found"}, nil
	}
	n.Status = types.NodeDraining
	if err := s.peer.RegisterNode(n); err != nil {
		return nil, raftStatus(err, "update node: %v", err)
	}
	s.kickReconciler()
	return &gen.DrainNodeResponse{Accepted: true}, nil
}

// UndrainNode lets a drained node take workloads again. Those already moved
// stay where they are.
func (s *Server) UndrainNode(_ context.Context, req *gen.UndrainNodeRequest) (*gen.UndrainNodeResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	n, ok := s.peer.State().Nodes[req.NodeId]
	if !ok {
		return &gen.UndrainNodeResponse{Reason: "node not found"}, nil
	}
	if n.Status == types.NodeDraining {
		n.Status = types.NodeHealthy
		if err := s.peer.RegisterNode(n); err != nil {
			return nil, raftStatus(err, "update node: %v", err)
		}
		s.kickReconciler()
	}
	return &gen.UndrainNodeResponse{Accepted: true}, nil
}

func (s *Server) GetClusterState(_ context.Context, _ *gen.GetClusterStateRequest) (*gen.GetClusterStateResponse, error) {
	state := s.peer.State()
	used := reserved(state)
	var nodes []*gen.Node
	for _, n := range state.Nodes {
		nodes = append(nodes, nodeWithReserved(n, used))
	}
	var workloads []*gen.Workload
	for _, wl := range state.Workloads {
		workloads = append(workloads, types.WorkloadToProto(wl))
	}
	var problems []string
	for node, actual := range s.allStates() {
		for _, p := range actual.Problems {
			problems = append(problems, node+": "+p)
		}
	}
	slices.Sort(problems)
	return &gen.GetClusterStateResponse{
		Nodes:     nodes,
		Workloads: workloads,
		LeaderId:  s.peer.LeaderID(),
		Problems:  problems,
	}, nil
}

func nodeWithReserved(n types.Node, used map[string]types.Resources) *gen.Node {
	out := types.NodeToProto(n)
	if out.Resources != nil {
		out.Resources.CpuMillisReserved = used[n.ID].CPUMillis
		out.Resources.MemoryBytesReserved = used[n.ID].MemoryBytes
	}
	return out
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// pickNode picks a healthy node for work that reserves nothing.
func (s *Server) pickNode() (nodeID, addr string, certDER []byte, err error) {
	return s.pickNodeFor(types.Workload{}, nil)
}

// pickNodeFor picks a node outside excluded for wl; see selectNode.
func (s *Server) pickNodeFor(wl types.Workload, excluded map[string]bool) (nodeID, addr string, certDER []byte, err error) {
	n, err := selectNode(s.peer.State(), wl, excluded)
	if err != nil {
		return "", "", nil, err
	}
	return n.ID, n.Address, n.TLSCert, nil
}

func (s *Server) dialNode(addr string, serverCertDER []byte) (*grpc.ClientConn, error) {
	tlsCfg := tlsutil.ClientTLSConfig(s.ownCert, serverCertDER)
	// Our own address may be on an interface that is down or has changed.
	if s.selfDial != "" && addr == s.peer.State().Nodes[s.nodeID].Address {
		addr = s.selfDial
	}
	return grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
}

// placementInFlight reports whether this leader is placing workloadID.
func (s *Server) placementInFlight(workloadID string) bool {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	return s.placing[workloadID]
}

// markRemoving marks t for removal and returns the record as it now stands, so
// teardown goes to the node it is on now, not the one the caller read.
func (s *Server) markRemoving(t types.Workload) (types.Workload, error) {
	var err error
	for range 5 {
		if current, ok := s.peer.State().Workloads[t.ID]; ok {
			t = current
		}
		t.Phase = types.PhaseRemoving
		var marked types.Workload
		if marked, err = s.peer.UpdateWorkload(t); err == nil {
			return marked, nil
		}
		if !errors.Is(err, internraft.ErrStaleWorkload) {
			break
		}
	}
	return t, err
}

func (s *Server) placeOnNode(ctx context.Context, addr string, certDER []byte, wl types.Workload) error {
	s.placingMu.Lock()
	if s.placing == nil {
		s.placing = make(map[string]bool)
	}
	s.placing[wl.ID] = true
	s.placingMu.Unlock()
	defer func() {
		s.placingMu.Lock()
		delete(s.placing, wl.ID)
		s.placingMu.Unlock()
	}()

	conn, err := s.dialNode(addr, certDER)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer conn.Close()
	node := gen.NewNodeServiceClient(conn)
	// The node gets only the registry logins its images need, for this one
	// placement; they are not stored with the workload.
	wl.RegistryLogins = s.RegistryLogins(ctx, types.WorkloadImages(wl))
	// Every placement path comes through here, so declared secrets are
	// prepared here and nowhere else.
	if hasServiceSecrets(wl) {
		if wl.SecretFetch, err = s.prepareSecrets(ctx, node, wl); err != nil {
			return fmt.Errorf("workload secrets: %w", err)
		}
	}
	resp, err := node.PlaceWorkload(ctx, &gen.PlaceWorkloadRequest{
		Workload: types.WorkloadToProto(wl),
	})
	if err != nil {
		return err
	}
	if !resp.Accepted {
		return fmt.Errorf("agent rejected: %s", resp.Reason)
	}
	return nil
}

func (s *Server) removeFromNode(ctx context.Context, addr string, certDER []byte, wl types.Workload) error {
	conn, err := s.dialNode(addr, certDER)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer conn.Close()
	resp, err := gen.NewNodeServiceClient(conn).RemoveWorkload(ctx, &gen.RemoveWorkloadRequest{
		WorkloadId:   wl.ID,
		Revision:     wl.Revision,
		WorkloadName: wl.Name(),
		IsStack:      wl.Kind == types.KindStack,
		KeepVolumes:  wl.KeepVolumes,
	})
	if err != nil {
		return err
	}
	if !resp.Accepted {
		return fmt.Errorf("agent rejected: %s", resp.Reason)
	}
	return nil
}

// ── Ingress ───────────────────────────────────────────────────────────────────

func (s *Server) CreateIngress(_ context.Context, req *gen.CreateIngressRequest) (*gen.CreateIngressResponse, error) {
	if req.ContainerFqdn == "" {
		return nil, status.Error(codes.InvalidArgument, "container_fqdn is required")
	}
	if req.ContainerPort == 0 {
		return nil, status.Error(codes.InvalidArgument, "container_port is required")
	}
	if req.ResponseTimeoutSeconds > 86400 {
		return nil, status.Error(codes.InvalidArgument, "response_timeout_seconds must be at most 86400")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	rule := types.IngressRule{
		ID:                     newID(),
		Name:                   req.Name,
		Host:                   req.Host,
		PathPrefix:             req.PathPrefix,
		StripPrefix:            req.StripPrefix,
		ContainerFQDN:          req.ContainerFqdn,
		ContainerPort:          req.ContainerPort,
		ResponseTimeoutSeconds: req.ResponseTimeoutSeconds,
		CreatedAt:              time.Now(),
	}
	if err := s.CheckIngressChange(rule); err != nil {
		return nil, err
	}
	if err := s.peer.ApplyIngress(rule); err != nil {
		return nil, raftStatus(err, "apply ingress: %v", err)
	}
	committed := s.peer.State().IngressRules[rule.ID]
	return &gen.CreateIngressResponse{RuleId: rule.ID, Accepted: true, SystemPort: committed.SystemPort}, nil
}

func (s *Server) DeleteIngress(_ context.Context, req *gen.DeleteIngressRequest) (*gen.DeleteIngressResponse, error) {
	if req.RuleId == "" {
		return nil, status.Error(codes.InvalidArgument, "rule_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	if app := ingressOwner(s.peer.State(), req.RuleId); app != "" {
		return nil, ownedError("this ingress rule", app)
	}
	if err := s.peer.RemoveIngress(req.RuleId); err != nil {
		return nil, raftStatus(err, "remove ingress: %v", err)
	}
	return &gen.DeleteIngressResponse{Accepted: true}, nil
}

func (s *Server) ListIngress(_ context.Context, _ *gen.ListIngressRequest) (*gen.ListIngressResponse, error) {
	state := s.peer.State()
	rules := make([]*gen.IngressRule, 0, len(state.IngressRules))
	for _, r := range state.IngressRules {
		rules = append(rules, types.IngressRuleToProto(r))
	}
	return &gen.ListIngressResponse{Rules: rules}, nil
}

// ── Services ──────────────────────────────────────────────────────────────────

func (s *Server) CreateService(_ context.Context, req *gen.CreateServiceRequest) (*gen.CreateServiceResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if req.ContainerFqdn == "" {
		return nil, status.Error(codes.InvalidArgument, "container_fqdn is required")
	}
	if req.ContainerPort == 0 {
		return nil, status.Error(codes.InvalidArgument, "container_port is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	if msg := BackendProblem(s.peer.State(), req.ContainerFqdn, req.ContainerPort); msg != "" {
		return nil, status.Error(codes.FailedPrecondition, msg)
	}
	svc := types.Service{
		ID:            newID(),
		Name:          req.Name,
		ContainerFQDN: req.ContainerFqdn,
		ContainerPort: req.ContainerPort,
		CreatedAt:     time.Now(),
	}
	if err := s.peer.ApplyService(svc); err != nil {
		return nil, raftStatus(err, "apply service: %v", err)
	}
	committed := s.peer.State().Services[svc.ID]
	return &gen.CreateServiceResponse{ServiceId: svc.ID, SystemPort: committed.SystemPort, Accepted: true}, nil
}

func (s *Server) DeleteService(_ context.Context, req *gen.DeleteServiceRequest) (*gen.DeleteServiceResponse, error) {
	if req.ServiceId == "" {
		return nil, status.Error(codes.InvalidArgument, "service_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	if err := s.peer.RemoveService(req.ServiceId); err != nil {
		return nil, raftStatus(err, "remove service: %v", err)
	}
	return &gen.DeleteServiceResponse{Accepted: true}, nil
}

func (s *Server) ListService(_ context.Context, _ *gen.ListServiceRequest) (*gen.ListServiceResponse, error) {
	state := s.peer.State()
	svcs := make([]*gen.Service, 0, len(state.Services))
	for _, svc := range state.Services {
		out := types.ServiceToProto(svc)
		out.BackendProblem = BackendProblem(state, svc.ContainerFQDN, svc.ContainerPort)
		svcs = append(svcs, out)
	}
	return &gen.ListServiceResponse{Services: svcs}, nil
}

// ── Secrets ───────────────────────────────────────────────────────────────────

func (s *Server) CreateSecret(ctx context.Context, req *gen.CreateSecretRequest) (*gen.CreateSecretResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := types.ValidateStoredName(req.Name); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.Value == "" {
		return nil, status.Error(codes.InvalidArgument, "value is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	// The OpenBao path is derived from the name, so writing first for a name
	// that already exists would overwrite that secret's value.
	for _, existing := range s.peer.State().Secrets {
		if existing.Name == req.Name {
			return nil, status.Errorf(codes.AlreadyExists, "secret name %q already exists", req.Name)
		}
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "openbao not configured: %v", err)
	}
	if err := bao.Health(ctx); err != nil {
		return nil, status.Errorf(codes.Unavailable, "openbao unreachable: %v", err)
	}
	sec := types.Secret{
		ID:        newID(),
		Name:      req.Name,
		BaoPath:   types.SecretPathPrefix + req.Name,
		CreatedAt: time.Now(),
	}
	if err := bao.Write(ctx, sec.BaoPath, req.Value); err != nil {
		return nil, status.Errorf(codes.Internal, "write to openbao: %v", err)
	}
	if err := s.peer.ApplySecret(sec); err != nil {
		// Best-effort: delete the value we just wrote so we don't leave orphans —
		// unless the FSM rejected the name, in which case the path belongs to
		// a secret that won a concurrent create.
		if !internraft.IsRejected(err) {
			_ = bao.Delete(ctx, sec.BaoPath)
		}
		return nil, raftStatus(err, "apply secret to raft: %v", err)
	}
	return &gen.CreateSecretResponse{SecretId: sec.ID, Accepted: true}, nil
}

func (s *Server) DeleteSecret(ctx context.Context, req *gen.DeleteSecretRequest) (*gen.DeleteSecretResponse, error) {
	if req.SecretId == "" {
		return nil, status.Error(codes.InvalidArgument, "secret_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	sec, ok := state.Secrets[req.SecretId]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "secret %q not found", req.SecretId)
	}
	if bao, err := s.baoClient(ctx); err == nil {
		_ = bao.Delete(ctx, sec.BaoPath) // best-effort; don't block Raft removal on OpenBao errors
	}
	if err := s.peer.RemoveSecret(req.SecretId); err != nil {
		return nil, raftStatus(err, "remove secret: %v", err)
	}
	return &gen.DeleteSecretResponse{Accepted: true}, nil
}

func (s *Server) ListSecrets(_ context.Context, _ *gen.ListSecretsRequest) (*gen.ListSecretsResponse, error) {
	state := s.peer.State()
	secrets := make([]*gen.Secret, 0, len(state.Secrets))
	for _, sec := range state.Secrets {
		secrets = append(secrets, types.SecretToProto(sec))
	}
	return &gen.ListSecretsResponse{Secrets: secrets}, nil
}

// ── Config values ─────────────────────────────────────────────────────────────

func (s *Server) CreateConfigValue(_ context.Context, req *gen.CreateConfigValueRequest) (*gen.CreateConfigValueResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := types.ValidateStoredName(req.Name); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.Value == "" {
		return nil, status.Error(codes.InvalidArgument, "value is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	now := time.Now()
	cv := types.ConfigValue{
		ID:        newID(),
		Name:      req.Name,
		Value:     req.Value,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.peer.ApplyConfigValue(cv); err != nil {
		return nil, raftStatus(err, "apply config value to raft: %v", err)
	}
	return &gen.CreateConfigValueResponse{ConfigId: cv.ID, Accepted: true}, nil
}

func (s *Server) UpdateConfigValue(_ context.Context, req *gen.UpdateConfigValueRequest) (*gen.UpdateConfigValueResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if req.Value == "" {
		return nil, status.Error(codes.InvalidArgument, "value is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	var found *types.ConfigValue
	for _, cv := range state.ConfigValues {
		if cv.Name == req.Name {
			c := cv
			found = &c
			break
		}
	}
	if found == nil {
		return nil, status.Errorf(codes.NotFound, "config value %q not found", req.Name)
	}
	found.Value = req.Value
	found.UpdatedAt = time.Now()
	if err := s.peer.ApplyConfigValue(*found); err != nil {
		return nil, raftStatus(err, "apply config value to raft: %v", err)
	}
	return &gen.UpdateConfigValueResponse{Accepted: true}, nil
}

func (s *Server) DeleteConfigValue(_ context.Context, req *gen.DeleteConfigValueRequest) (*gen.DeleteConfigValueResponse, error) {
	if req.ConfigId == "" {
		return nil, status.Error(codes.InvalidArgument, "config_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	if _, ok := state.ConfigValues[req.ConfigId]; !ok {
		return nil, status.Errorf(codes.NotFound, "config value %q not found", req.ConfigId)
	}
	if err := s.peer.RemoveConfigValue(req.ConfigId); err != nil {
		return nil, raftStatus(err, "remove config value: %v", err)
	}
	return &gen.DeleteConfigValueResponse{Accepted: true}, nil
}

func (s *Server) ListConfigValues(_ context.Context, _ *gen.ListConfigValuesRequest) (*gen.ListConfigValuesResponse, error) {
	state := s.peer.State()
	values := make([]*gen.ConfigValue, 0, len(state.ConfigValues))
	for _, cv := range state.ConfigValues {
		values = append(values, types.ConfigValueToProto(cv))
	}
	return &gen.ListConfigValuesResponse{ConfigValues: values}, nil
}

// ── Cron jobs ────────────────────────────────────────────────────────────────

func (s *Server) CreateCronJob(_ context.Context, req *gen.CreateCronJobRequest) (*gen.CreateCronJobResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if req.Schedule == "" {
		return nil, status.Error(codes.InvalidArgument, "schedule is required")
	}
	if req.Image == "" {
		return nil, status.Error(codes.InvalidArgument, "image is required")
	}
	if req.TimeoutSeconds <= 0 {
		return nil, status.Error(codes.InvalidArgument, "timeout_seconds must be > 0")
	}
	if _, err := cron.ParseStandard(req.Schedule); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid cron schedule %q: %v", req.Schedule, err)
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	now := time.Now()
	job := types.CronJobSpecFromProto(&gen.CronJobSpec{
		Name:             req.Name,
		Schedule:         req.Schedule,
		Image:            req.Image,
		Command:          req.Command,
		Env:              req.Env,
		Networks:         req.Networks,
		InsecureRegistry: req.InsecureRegistry,
		TimeoutSeconds:   req.TimeoutSeconds,
		DeliveryTag:      req.DeliveryTag,
	})
	job.ID = newID()
	job.CreatedAt, job.UpdatedAt = now, now
	if job.DeliveryTag == types.DeliveryUnspecified {
		job.DeliveryTag = types.AtLeastOnce
	}
	if err := s.peer.ApplyCronJob(job); err != nil {
		return nil, raftStatus(err, "apply cron job to raft: %v", err)
	}
	return &gen.CreateCronJobResponse{JobId: job.ID, Accepted: true}, nil
}

func (s *Server) DeleteCronJob(_ context.Context, req *gen.DeleteCronJobRequest) (*gen.DeleteCronJobResponse, error) {
	if req.JobId == "" {
		return nil, status.Error(codes.InvalidArgument, "job_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	if _, ok := state.CronJobs[req.JobId]; !ok {
		return nil, status.Errorf(codes.NotFound, "cron job %q not found", req.JobId)
	}
	if err := s.peer.RemoveCronJob(req.JobId); err != nil {
		return nil, raftStatus(err, "remove cron job: %v", err)
	}
	return &gen.DeleteCronJobResponse{Accepted: true}, nil
}

func (s *Server) ListCronJobs(_ context.Context, _ *gen.ListCronJobsRequest) (*gen.ListCronJobsResponse, error) {
	state := s.peer.State()
	jobs := make([]*gen.CronJobSpec, 0, len(state.CronJobs))
	for _, job := range state.CronJobs {
		jobs = append(jobs, types.CronJobSpecToProto(job))
	}
	return &gen.ListCronJobsResponse{Jobs: jobs}, nil
}

func (s *Server) SetCronJobPaused(_ context.Context, req *gen.SetCronJobPausedRequest) (*gen.SetCronJobPausedResponse, error) {
	if req.JobId == "" {
		return nil, status.Error(codes.InvalidArgument, "job_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	job, ok := state.CronJobs[req.JobId]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "cron job %q not found", req.JobId)
	}
	job.Paused = req.Paused
	job.UpdatedAt = time.Now()
	if err := s.peer.ApplyCronJob(job); err != nil {
		return nil, raftStatus(err, "apply cron job to raft: %v", err)
	}
	return &gen.SetCronJobPausedResponse{Accepted: true}, nil
}

func (s *Server) RunCronJobNow(ctx context.Context, req *gen.RunCronJobNowRequest) (*gen.RunCronJobNowResponse, error) {
	if req.JobId == "" {
		return nil, status.Error(codes.InvalidArgument, "job_id is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	if s.cronScheduler == nil {
		return nil, status.Error(codes.FailedPrecondition, "cron scheduler not initialized")
	}
	job, ok := s.peer.State().CronJobs[req.JobId]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "cron job %q not found", req.JobId)
	}
	firingID, err := s.cronScheduler.claimAndExecute(ctx, job, time.Now())
	if err != nil {
		return &gen.RunCronJobNowResponse{Accepted: false, Reason: err.Error()}, nil
	}
	return &gen.RunCronJobNowResponse{FiringId: firingID, Accepted: true}, nil
}

func (s *Server) ListCronFirings(_ context.Context, req *gen.ListCronFiringsRequest) (*gen.ListCronFiringsResponse, error) {
	if req.JobId == "" {
		return nil, status.Error(codes.InvalidArgument, "job_id is required")
	}
	state := s.peer.State()
	firings := make([]*gen.CronFiring, 0)
	for _, fr := range state.CronFirings {
		if fr.JobID == req.JobId {
			firings = append(firings, types.CronFiringToProto(fr))
		}
	}
	return &gen.ListCronFiringsResponse{Firings: firings}, nil
}

// ── OpenBao configuration ─────────────────────────────────────────────────────

func (s *Server) SetOpenBaoConfig(ctx context.Context, req *gen.SetOpenBaoConfigRequest) (*gen.SetOpenBaoConfigResponse, error) {
	if req.Address == "" {
		return nil, status.Error(codes.InvalidArgument, "address is required")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	cfg := types.OpenBaoConfig{
		Address:            req.Address,
		Token:              req.Token,
		Mount:              req.Mount,
		InsecureSkipVerify: req.InsecureSkipVerify,
		RoleID:             req.RoleId,
		SecretID:           req.SecretId,
		AuthMount:          req.AuthMount,
	}
	// Validate the connection (and, for AppRole, the login itself) before persisting.
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao, err := s.bao.Client(ctx, cfg, caBundle)
	if err != nil {
		return &gen.SetOpenBaoConfigResponse{Accepted: false, Reason: "login failed: " + err.Error()}, nil
	}
	if err := bao.Health(ctx); err != nil {
		return &gen.SetOpenBaoConfigResponse{Accepted: false, Reason: "health check failed: " + err.Error()}, nil
	}
	if err := bao.CheckSecretAccess(ctx, types.SecretPathPrefix); err != nil {
		return &gen.SetOpenBaoConfigResponse{Accepted: false, Reason: err.Error()}, nil
	}
	if err := s.peer.SetOpenBaoConfig(cfg); err != nil {
		return nil, raftStatus(err, "store openbao config: %v", err)
	}
	return &gen.SetOpenBaoConfigResponse{Accepted: true}, nil
}

func (s *Server) GetOpenBaoStatus(ctx context.Context, _ *gen.GetOpenBaoStatusRequest) (*gen.GetOpenBaoStatusResponse, error) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		return &gen.GetOpenBaoStatusResponse{Configured: false}, nil
	}
	resp := &gen.GetOpenBaoStatusResponse{
		Configured:         true,
		Address:            cfg.Address,
		Mount:              cfg.Mount,
		InsecureSkipVerify: cfg.InsecureSkipVerify,
		RoleId:             cfg.RoleID,
		AuthMount:          cfg.AuthMount,
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		resp.Error = err.Error()
		return resp, nil
	}
	if err := bao.Health(ctx); err != nil {
		resp.Error = err.Error()
	} else {
		resp.Connected = true
	}
	return resp, nil
}

// GetBaoSealStatus reports OpenBao's initialization/seal state. It calls
// /v1/sys/seal-status directly (not through baoClient's Health gate) since
// that endpoint — unlike most others — must be readable while sealed.
func (s *Server) GetBaoSealStatus(ctx context.Context, _ *gen.GetBaoSealStatusRequest) (*gen.GetBaoSealStatusResponse, error) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		return &gen.GetBaoSealStatusResponse{Configured: false}, nil
	}
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao := baoclient.New(cfg.Address, cfg.Token, cfg.Mount, caBundle, cfg.InsecureSkipVerify)
	st, err := bao.SealStatus(ctx)
	if err != nil {
		return &gen.GetBaoSealStatusResponse{Configured: true, Error: err.Error()}, nil
	}
	return &gen.GetBaoSealStatusResponse{
		Configured:  true,
		Reachable:   true,
		Initialized: st.Initialized,
		Sealed:      st.Sealed,
		Progress:    int32(st.Progress),
		Threshold:   int32(st.Threshold),
		Shares:      int32(st.Shares),
	}, nil
}

// UnsealBao submits one Shamir unseal key share to OpenBao. It does not
// require Raft leadership: it mutates OpenBao's own seal state, not cluster
// state, and OpenBaoConfig is replicated so any node can serve it.
func (s *Server) UnsealBao(ctx context.Context, req *gen.UnsealBaoRequest) (*gen.UnsealBaoResponse, error) {
	if req.Key == "" {
		return nil, status.Error(codes.InvalidArgument, "key is required")
	}
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		return &gen.UnsealBaoResponse{Accepted: false, Reason: "OpenBao is not configured — set an address via the Secrets page or ctl"}, nil
	}
	caBundle := types.OpenBaoTrustBundle(s.peer.State().TrustedCAs)
	bao := baoclient.New(cfg.Address, cfg.Token, cfg.Mount, caBundle, cfg.InsecureSkipVerify)
	st, err := bao.Unseal(ctx, req.Key)
	if err != nil {
		return &gen.UnsealBaoResponse{Accepted: false, Reason: err.Error()}, nil
	}
	return &gen.UnsealBaoResponse{
		Accepted:  true,
		Sealed:    st.Sealed,
		Progress:  int32(st.Progress),
		Threshold: int32(st.Threshold),
	}, nil
}

// RunNetworkTroubleshoot analyzes this node's nerdctl networking setup and,
// if req.Target is set, also runs throwaway connectivity tests from each
// network to it. Deliberately does not call requireLeader — this is
// node-local diagnostics (routes, bridges, and ephemeral test containers
// only make sense on the node that's actually asked), not a Raft mutation.
func (s *Server) RunNetworkTroubleshoot(ctx context.Context, req *gen.RunNetworkTroubleshootRequest) (*gen.RunNetworkTroubleshootResponse, error) {
	if s.agent == nil {
		return nil, status.Error(codes.Unavailable, "network troubleshooter is not available on this node")
	}
	report, err := s.agent.AnalyzeNetworks(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "analyze networks: %v", err)
	}

	if req.Target != "" {
		if s.nettestImage == "" {
			return nil, status.Error(codes.FailedPrecondition, "connectivity testing is unavailable: this node's orchestrator build has no embedded nettest probe image")
		}
		combos := nettroubleshoot.DefaultNetworkCombos(report)
		results, err := s.agent.TestNetworkConnectivity(ctx, s.nettestImage, req.Target, combos, 3*time.Second)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "test connectivity: %v", err)
		}
		report.ConnTests = results
	}

	reportJSON, err := json.Marshal(report)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal report: %v", err)
	}
	logPath, err := report.WriteLog(s.dataDir)
	if err != nil {
		slog.Warn("network troubleshoot: failed to persist report log", "err", err)
	}

	return &gen.RunNetworkTroubleshootResponse{
		ReportJson: string(reportJSON),
		ReportText: report.String(),
		LogPath:    logPath,
	}, nil
}

func phaseIn(phase types.WorkloadPhase, phases []gen.WorkloadPhase) bool {
	for _, p := range phases {
		if types.WorkloadPhase(p) == phase {
			return true
		}
	}
	return false
}

// raftStatus formats a gRPC status for an error from a Peer mutation: FSM
// rejections (name taken, pool exhausted) are FailedPrecondition, anything
// else (lost leadership, timeouts) is Internal.
func raftStatus(err error, format string, args ...any) error {
	code := codes.Internal
	if internraft.IsRejected(err) {
		code = codes.FailedPrecondition
	}
	return status.Errorf(code, format, args...)
}
