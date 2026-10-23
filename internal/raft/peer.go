package raft

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"

	"github.com/eghansah/orchestrator/pkg/types"
)

const applyTimeout = 5 * time.Second

// Config holds the parameters needed to start a Raft peer.
type Config struct {
	NodeID    string
	BindAddr  string // host:port for Raft TCP transport (must be ≥1024 in usermode)
	DataDir   string // persistent storage: raft.db, snapshots/
	Bootstrap bool   // set true only for the very first node in a new cluster
}

// Peer wraps a hashicorp/raft instance and exposes the cluster's desired state.
type Peer struct {
	raft   *raft.Raft
	fsm    *fsm
	config Config
}

// NewPeer creates and starts a Raft peer. All operations are usermode-safe
// (TCP transport, boltdb storage, file-based snapshots — no root required).
func NewPeer(cfg Config) (*Peer, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	rc := raft.DefaultConfig()
	rc.LocalID = raft.ServerID(cfg.NodeID)

	boltPath := filepath.Join(cfg.DataDir, "raft.db")
	boltStore, err := raftboltdb.New(raftboltdb.Options{
		Path:        boltPath,
		BoltOptions: &bbolt.Options{Timeout: 2 * time.Second},
	})
	if err != nil {
		return nil, fmt.Errorf("open bolt store: %w", err)
	}

	snapshotDir := filepath.Join(cfg.DataDir, "snapshots")
	snapStore, err := raft.NewFileSnapshotStore(snapshotDir, 3, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("open snapshot store: %w", err)
	}

	addr, err := net.ResolveTCPAddr("tcp", cfg.BindAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve bind addr: %w", err)
	}
	transport, err := raft.NewTCPTransport(cfg.BindAddr, addr, 3, 10*time.Second, os.Stderr)
	if err != nil {
		return nil, fmt.Errorf("create TCP transport: %w", err)
	}

	return startPeer(cfg, rc, boltStore, boltStore, snapStore, transport)
}

// NewInmemPeer starts a single-voter peer backed by in-memory log, snapshot
// and transport, and waits until it is leader. Intended for tests that need a
// real Raft-backed Peer without touching disk or the network.
func NewInmemPeer(nodeID string) (*Peer, error) {
	rc := raft.DefaultConfig()
	rc.LocalID = raft.ServerID(nodeID)
	rc.HeartbeatTimeout = 50 * time.Millisecond
	rc.ElectionTimeout = 50 * time.Millisecond
	rc.LeaderLeaseTimeout = 50 * time.Millisecond
	rc.CommitTimeout = 5 * time.Millisecond
	rc.LogOutput = io.Discard

	store := raft.NewInmemStore()
	addr, transport := raft.NewInmemTransport("")
	cfg := Config{NodeID: nodeID, BindAddr: string(addr), Bootstrap: true}
	p, err := startPeer(cfg, rc, store, store, raft.NewInmemSnapshotStore(), transport)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for !p.IsLeader() {
		if time.Now().After(deadline) {
			_ = p.Shutdown()
			return nil, fmt.Errorf("in-memory peer %q did not become leader", nodeID)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return p, nil
}

func startPeer(cfg Config, rc *raft.Config, logs raft.LogStore, stable raft.StableStore, snaps raft.SnapshotStore, transport raft.Transport) (*Peer, error) {
	f := newFSM()
	r, err := raft.NewRaft(rc, f, logs, stable, snaps, transport)
	if err != nil {
		return nil, fmt.Errorf("create raft: %w", err)
	}

	if cfg.Bootstrap {
		configuration := raft.Configuration{
			Servers: []raft.Server{
				{ID: raft.ServerID(cfg.NodeID), Address: raft.ServerAddress(cfg.BindAddr)},
			},
		}
		if fut := r.BootstrapCluster(configuration); fut.Error() != nil {
			return nil, fmt.Errorf("bootstrap cluster: %w", fut.Error())
		}
	}

	return &Peer{raft: r, fsm: f, config: cfg}, nil
}

func (p *Peer) IsLeader() bool {
	return p.raft.State() == raft.Leader
}

// LeaderAddr returns the Raft transport address of the current leader.
func (p *Peer) LeaderAddr() string {
	addr, _ := p.raft.LeaderWithID()
	return string(addr)
}

// LeaderID returns the node ID of the current Raft leader.
func (p *Peer) LeaderID() string {
	_, id := p.raft.LeaderWithID()
	return string(id)
}

// State returns the current desired cluster state as seen by this node. The
// result is an immutable snapshot shared with other readers: later commands do
// not change it and writing to it cannot change cluster state, but callers must
// not modify it — use ClusterState.Clone for a private copy. All changes go
// through the Raft-backed mutation methods.
func (p *Peer) State() ClusterState {
	return p.fsm.State()
}

// AddVoter adds a new peer to the cluster. Must be called on the leader.
func (p *Peer) AddVoter(nodeID, addr string) error {
	f := p.raft.AddVoter(raft.ServerID(nodeID), raft.ServerAddress(addr), 0, applyTimeout)
	return f.Error()
}

// ApplyWorkload writes a workload into the Raft log.
func (p *Peer) ApplyWorkload(wl types.Workload) error {
	return p.apply(cmdApplyWorkload, wl)
}

// RemoveWorkload removes a workload from the Raft log.
func (p *Peer) RemoveWorkload(workloadID string) error {
	return p.apply(cmdRemoveWorkload, workloadID)
}

// RegisterNode adds or updates a node record in the Raft log.
func (p *Peer) RegisterNode(n types.Node) error {
	return p.apply(cmdRegisterNode, n)
}

// UpdateNodeMesh records a registered node's new self-reported mesh public
// key and endpoint, leaving its subnet, status, resources and addresses
// untouched. Unchanged facts cause no Raft write. Callers validate the facts.
func (p *Peer) UpdateNodeMesh(nodeID, pubKey, endpoint string) (changed bool, err error) {
	n, ok := p.State().Nodes[nodeID]
	if !ok {
		return false, fmt.Errorf("node %s is not registered", nodeID)
	}
	if n.MeshPubKey == pubKey && n.MeshEndpoint == endpoint {
		return false, nil
	}
	n.MeshPubKey, n.MeshEndpoint = pubKey, endpoint
	if err := p.apply(cmdRegisterNode, nodeRegistration{Node: n, MeshUpdateOnly: true}); err != nil {
		return false, err
	}
	return true, nil
}

// AssignWorkload records a scheduler placement decision in the Raft log.
func (p *Peer) AssignWorkload(workloadID, nodeID string) error {
	payload := struct {
		WorkloadID string `json:"wid"`
		NodeID     string `json:"nid"`
	}{WorkloadID: workloadID, NodeID: nodeID}
	return p.apply(cmdAssignWorkload, payload)
}

// ApplyIngress writes an ingress rule into the Raft log.
func (p *Peer) ApplyIngress(rule types.IngressRule) error {
	return p.apply(cmdApplyIngress, rule)
}

// RemoveIngress removes an ingress rule from the Raft log.
func (p *Peer) RemoveIngress(ruleID string) error {
	return p.apply(cmdRemoveIngress, ruleID)
}

// ApplyService writes a service into the Raft log.
func (p *Peer) ApplyService(svc types.Service) error {
	return p.apply(cmdApplyService, svc)
}

// RemoveService removes a service from the Raft log.
func (p *Peer) RemoveService(serviceID string) error {
	return p.apply(cmdRemoveService, serviceID)
}

// ApplyDomain writes a domain (TLS cert store entry) into the Raft log.
func (p *Peer) ApplyDomain(d types.Domain) error {
	return p.apply(cmdApplyDomain, d)
}

// RemoveDomain removes a domain from the Raft log.
func (p *Peer) RemoveDomain(domainID string) error {
	return p.apply(cmdRemoveDomain, domainID)
}

// ApplyUser writes a user account (AD allowlist entry) into the Raft log.
func (p *Peer) ApplyUser(u types.User) error {
	return p.apply(cmdApplyUser, u)
}

// RemoveUser removes a user account from the Raft log.
func (p *Peer) RemoveUser(userID string) error {
	return p.apply(cmdRemoveUser, userID)
}

// ApplyRegistry writes a container registry into the Raft log.
func (p *Peer) ApplyRegistry(r types.Registry) error {
	return p.apply(cmdApplyRegistry, r)
}

// RemoveRegistry removes a container registry from the Raft log.
func (p *Peer) RemoveRegistry(registryID string) error {
	return p.apply(cmdRemoveRegistry, registryID)
}

// ApplyTemplate writes a workload template into the Raft log.
func (p *Peer) ApplyTemplate(t types.WorkloadTemplate) error {
	return p.apply(cmdApplyTemplate, t)
}

// RemoveTemplate removes a workload template from the Raft log.
func (p *Peer) RemoveTemplate(id string) error {
	return p.apply(cmdRemoveTemplate, id)
}

// ApplySecret writes a secret reference (OpenBao path) into the Raft log.
func (p *Peer) ApplySecret(s types.Secret) error {
	return p.apply(cmdApplySecret, s)
}

// RemoveSecret removes a secret from the Raft log.
func (p *Peer) RemoveSecret(id string) error {
	return p.apply(cmdRemoveSecret, id)
}

// ApplyConfigValue writes a config value into the Raft log.
func (p *Peer) ApplyConfigValue(cv types.ConfigValue) error {
	return p.apply(cmdApplyConfigValue, cv)
}

// RemoveConfigValue removes a config value from the Raft log.
func (p *Peer) RemoveConfigValue(id string) error {
	return p.apply(cmdRemoveConfigValue, id)
}

// SetOpenBaoConfig stores the OpenBao connection config in the Raft log.
func (p *Peer) SetOpenBaoConfig(cfg types.OpenBaoConfig) error {
	return p.apply(cmdSetOpenBaoConfig, cfg)
}

// ApplyCronJob writes a cron job definition into the Raft log (also used to
// pause/resume, via a read-modify-write of the Paused field).
func (p *Peer) ApplyCronJob(job types.CronJobSpec) error {
	return p.apply(cmdApplyCronJob, job)
}

// RemoveCronJob removes a cron job from the Raft log.
func (p *Peer) RemoveCronJob(id string) error {
	return p.apply(cmdRemoveCronJob, id)
}

// ClaimCronFiring records a new attempt to run a cron job at a specific
// scheduled time. Rejected by the FSM if a Claimed/Running/Succeeded firing
// already exists for the same (JobID, ScheduledAt).
func (p *Peer) ClaimCronFiring(f types.CronFiring) error {
	return p.apply(cmdClaimCronFiring, f)
}

// MarkCronFiringRunning transitions a claimed firing to Running.
func (p *Peer) MarkCronFiringRunning(firingID string, startedAt time.Time) error {
	return p.apply(cmdMarkCronFiringRunning, types.CronFiring{ID: firingID, StartedAt: startedAt})
}

// ApplyCronFiringResult records a firing's terminal outcome and triggers
// per-job history pruning.
func (p *Peer) ApplyCronFiringResult(result types.CronFiring) error {
	return p.apply(cmdApplyCronFiringResult, result)
}

// ApplyTrustedCA writes a trusted CA certificate into the Raft log.
func (p *Peer) ApplyTrustedCA(ca types.TrustedCA) error {
	return p.apply(cmdApplyTrustedCA, ca)
}

// RemoveTrustedCA removes a trusted CA certificate from the Raft log.
func (p *Peer) RemoveTrustedCA(id string) error {
	return p.apply(cmdRemoveTrustedCA, id)
}

// ApplyHeadlessService adds or updates a headless service. Callers validate
// the target and mesh-name collisions; the FSM enforces alias uniqueness.
func (p *Peer) ApplyHeadlessService(hs types.HeadlessService) error {
	return p.apply(cmdApplyHeadlessService, hs)
}

// RemoveHeadlessService deletes a headless service; its workloads are untouched.
func (p *Peer) RemoveHeadlessService(id string) error {
	return p.apply(cmdRemoveHeadlessService, id)
}

// AppliedIndex returns the index of the last log entry applied to the FSM.
func (p *Peer) AppliedIndex() uint64 {
	return p.raft.AppliedIndex()
}

// ForceSnapshot takes an immediate Raft snapshot and compacts the log up to
// the snapshot index, removing historical log entries that contained ciphertext.
func (p *Peer) ForceSnapshot() error {
	return p.raft.Snapshot().Error()
}

// Shutdown gracefully stops the Raft instance, closing the TCP transport and
// the BoltDB store. Must be called before process exit to release the file lock.
func (p *Peer) Shutdown() error {
	return p.raft.Shutdown().Error()
}

func (p *Peer) apply(t cmdType, payload any) error {
	if !p.IsLeader() {
		return fmt.Errorf("not the leader")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	cmd, err := json.Marshal(command{Type: t, Data: data})
	if err != nil {
		return err
	}
	fut := p.raft.Apply(cmd, applyTimeout)
	if err := fut.Error(); err != nil {
		return err // Raft-level failure: leadership lost, timeout, shutdown
	}
	// The FSM's own verdict travels in Response(), not Error().
	if err, ok := fut.Response().(error); ok && err != nil {
		return &RejectedError{err: err}
	}
	return nil
}

// RejectedError is returned when a command was committed to the Raft log but
// the FSM refused to apply it (name already taken, pool exhausted, conflicting
// cron claim, ...). Cluster state is unchanged by a rejected command.
type RejectedError struct{ err error }

func (e *RejectedError) Error() string { return e.err.Error() }
func (e *RejectedError) Unwrap() error { return e.err }

// IsRejected reports whether err is an FSM rejection rather than a Raft or
// transport failure.
func IsRejected(err error) bool {
	var r *RejectedError
	return errors.As(err, &r)
}
