package raft

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/pkg/types"
)

const applyTimeout = 5 * time.Second

// Config holds the parameters needed to start a Raft peer.
type Config struct {
	NodeID   string
	BindAddr string // host:port for the Raft transport (must be ≥1024 in usermode)
	// AdvertiseAddr is what other nodes are told to connect to, when BindAddr
	// is not that (such as 0.0.0.0). Empty means BindAddr.
	AdvertiseAddr string
	DataDir       string // persistent storage: raft.db, snapshots/, trusted-peers.json
	Bootstrap     bool   // set true only for the very first node in a new cluster
	// TLSCert is this node's identity on the Raft transport, which runs over
	// mutual TLS (see tlsStreamLayer). Required by NewPeer.
	TLSCert *tls.Certificate
}

// Peer wraps a hashicorp/raft instance and exposes the cluster's desired state.
type Peer struct {
	raft   *raft.Raft
	fsm    *fsm
	config Config
	trust  *trustStore // nil for in-memory peers
	stop   chan struct{}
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

	if cfg.TLSCert == nil {
		return nil, errors.New("raft transport requires a TLS certificate")
	}
	if cfg.AdvertiseAddr == "" {
		cfg.AdvertiseAddr = cfg.BindAddr
	}
	addr, err := net.ResolveTCPAddr("tcp", cfg.AdvertiseAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve advertise addr: %w", err)
	}
	trust, err := openTrustStore(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("open raft trust store: %w", err)
	}
	if len(cfg.TLSCert.Certificate) > 0 {
		if err := trust.add(cfg.TLSCert.Certificate[0]); err != nil {
			return nil, fmt.Errorf("persist own certificate: %w", err)
		}
	}
	f := newFSM()
	stream, err := newTLSStreamLayer(cfg.BindAddr, addr, *cfg.TLSCert, func(der []byte) bool {
		return trust.contains(der) || pinnedIn(f.State(), der)
	}, f.revoked)
	if err != nil {
		return nil, fmt.Errorf("listen for raft: %w", err)
	}
	transport := raft.NewNetworkTransport(stream, 3, 10*time.Second, os.Stderr)

	p, err := startPeer(cfg, rc, f, boltStore, boltStore, snapStore, transport)
	if err != nil {
		return nil, err
	}
	p.trust = trust
	go p.syncTrustStore()
	return p, nil
}

// pinnedIn reports whether der is a node certificate in state.
func pinnedIn(state ClusterState, der []byte) bool {
	for _, n := range state.Nodes {
		if bytes.Equal(n.TLSCert, der) {
			return true
		}
	}
	return false
}

// syncTrustStore copies every node certificate in cluster state into the
// local trust store, so the Raft transport still accepts those members
// after a restart restores only an older snapshot.
func (p *Peer) syncTrustStore() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var ders [][]byte
		for _, n := range p.State().Nodes {
			ders = append(ders, n.TLSCert)
		}
		if err := p.trust.remove(p.IsRevoked); err != nil {
			slog.Warn("raft: drop revoked certificates failed", "err", err)
		}
		if err := p.trust.add(ders...); err != nil {
			slog.Warn("raft: persist trusted peer certificates failed", "err", err)
		}
		select {
		case <-p.stop:
			return
		case <-ticker.C:
		}
	}
}

// TrustPeerCert adds der to the certificates the Raft transport accepts.
// A joining node calls it with the leader certificate it authenticated over
// gRPC, so it accepts that leader's connection before any log arrives.
func (p *Peer) TrustPeerCert(der []byte) error {
	if p.trust == nil {
		return nil
	}
	return p.trust.add(der)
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
	p, err := startPeer(cfg, rc, newFSM(), store, store, raft.NewInmemSnapshotStore(), transport)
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

func startPeer(cfg Config, rc *raft.Config, f *fsm, logs raft.LogStore, stable raft.StableStore, snaps raft.SnapshotStore, transport raft.Transport) (*Peer, error) {
	r, err := raft.NewRaft(rc, f, logs, stable, snaps, transport)
	if err != nil {
		return nil, fmt.Errorf("create raft: %w", err)
	}

	if cfg.AdvertiseAddr == "" {
		cfg.AdvertiseAddr = cfg.BindAddr
	}
	if cfg.Bootstrap {
		configuration := raft.Configuration{
			Servers: []raft.Server{
				{ID: raft.ServerID(cfg.NodeID), Address: raft.ServerAddress(cfg.AdvertiseAddr)},
			},
		}
		// ErrCantBootstrap means this node already has state: a normal restart.
		if err := r.BootstrapCluster(configuration).Error(); err != nil && !errors.Is(err, raft.ErrCantBootstrap) {
			return nil, fmt.Errorf("bootstrap cluster: %w", err)
		}
	}

	return &Peer{raft: r, fsm: f, config: cfg, stop: make(chan struct{})}, nil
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

// ErrStaleWorkload means the workload changed, or was removed, since the
// writer read it. Read it again before deciding what to do.
var ErrStaleWorkload = errors.New("changed since it was read")

type workloadWrite struct {
	Workload types.Workload `json:"workload"`
	Create   bool           `json:"create,omitempty"`
}

// CreateWorkload stores a new workload and returns it as committed.
func (p *Peer) CreateWorkload(wl types.Workload) (types.Workload, error) {
	return p.writeWorkload(workloadWrite{Workload: wl, Create: true})
}

// UpdateWorkload stores wl only if the stored workload is still at
// wl.Revision, and returns it as committed.
func (p *Peer) UpdateWorkload(wl types.Workload) (types.Workload, error) {
	return p.writeWorkload(workloadWrite{Workload: wl})
}

func (p *Peer) writeWorkload(w workloadWrite) (types.Workload, error) {
	// While an older member remains, write unchecked as before: it would stop
	// on the checked command.
	var err error
	if p.RequireProtocol(commandProtocol[cmdWriteWorkload]) != nil {
		err = p.ApplyWorkload(w.Workload)
	} else {
		err = p.apply(cmdWriteWorkload, w)
	}
	if err != nil {
		return w.Workload, err
	}
	// Port allocations and the revision are assigned by the state machine.
	// The leader is the only writer and has applied its own command.
	committed, ok := p.State().Workloads[w.Workload.ID]
	if !ok {
		return w.Workload, fmt.Errorf("workload %s: %w", w.Workload.ID, ErrStaleWorkload)
	}
	return committed, nil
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

// UpdateNodeResources records the size a registered node reports. An unreported
// or unchanged size causes no Raft write.
func (p *Peer) UpdateNodeResources(nodeID string, res types.NodeResources) (changed bool, err error) {
	n, ok := p.State().Nodes[nodeID]
	if !ok {
		return false, fmt.Errorf("node %s is not registered", nodeID)
	}
	if res.CPUCores == 0 || res.MemoryBytes == 0 || n.Resources == res {
		return false, nil
	}
	n.Resources = res
	if err := p.apply(cmdRegisterNode, nodeRegistration{Node: n, ResourcesUpdateOnly: true}); err != nil {
		return false, err
	}
	return true, nil
}

// UpdateNodeProtocol records the protocol version a registered node reports,
// which may be lower than before. An unchanged version causes no Raft write.
func (p *Peer) UpdateNodeProtocol(nodeID string, version uint32) (changed bool, err error) {
	n, ok := p.State().Nodes[nodeID]
	if !ok {
		return false, fmt.Errorf("node %s is not registered", nodeID)
	}
	if n.ProtocolVersion == version {
		return false, nil
	}
	n.ProtocolVersion = version
	if err := p.apply(cmdRegisterNode, nodeRegistration{Node: n, ProtocolUpdateOnly: true}); err != nil {
		return false, err
	}
	return true, nil
}

// RequireProtocol returns an error naming the cluster members that have not
// reported at least version, ignoring this node (which runs this build) and
// the except IDs. apply calls it for every command that needs it.
func (p *Peer) RequireProtocol(version uint32, except ...string) error {
	future := p.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		return fmt.Errorf("read raft membership: %w", err)
	}
	nodes := p.State().Nodes
	members := make(map[string]bool, len(nodes))
	for id := range nodes {
		members[id] = true
	}
	for _, server := range future.Configuration().Servers {
		members[string(server.ID)] = true
	}
	var older []string
	for id := range members {
		if id != p.config.NodeID && !slices.Contains(except, id) && nodes[id].ProtocolVersion < version {
			older = append(older, id)
		}
	}
	if len(older) == 0 {
		return nil
	}
	slices.Sort(older)
	return fmt.Errorf("every node must be upgraded first; still older or not yet reported: %s", strings.Join(older, ", "))
}

// IsMember reports whether id has a node record or a place in the Raft
// configuration.
func (p *Peer) IsMember(id string) bool {
	if _, ok := p.State().Nodes[id]; ok {
		return true
	}
	future := p.raft.GetConfiguration()
	return future.Error() == nil && slices.ContainsFunc(future.Configuration().Servers,
		func(s raft.Server) bool { return string(s.ID) == id })
}

// IsRevoked reports whether der is the certificate of a removed node.
func (p *Peer) IsRevoked(der []byte) bool { return p.fsm.revoked(der) }

// RemoveNodes takes nodes out of the Raft configuration, then drops their
// records and revokes their certificates. Repeating it after a partial
// failure completes it.
func (p *Peer) RemoveNodes(ids []string, at time.Time) error {
	if !p.IsLeader() {
		return fmt.Errorf("not the leader")
	}
	if slices.Contains(ids, p.config.NodeID) {
		return &RejectedError{err: errors.New("cannot remove the leader")}
	}
	// Checked before anything changes, so a refusal leaves the cluster alone.
	if err := p.RequireProtocol(commandProtocol[cmdRemoveNode], ids...); err != nil {
		return &RejectedError{err: err}
	}
	for _, id := range ids {
		if err := p.raft.RemoveServer(raft.ServerID(id), 0, applyTimeout).Error(); err != nil {
			return fmt.Errorf("remove %s from raft: %w", id, err)
		}
	}
	return p.apply(cmdRemoveNode, removeNodes{IDs: ids, At: at})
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
	if err := types.ValidateIngressHost(rule.Host); err != nil {
		return &RejectedError{err}
	}
	if err := types.ValidateIngressPath(rule.PathPrefix); err != nil {
		return &RejectedError{err}
	}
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
	// Only a new or changed name is checked, so that a domain stored before the
	// check existed can still be disabled or renewed.
	if old, ok := p.State().Domains[d.ID]; !ok || old.Name != d.Name {
		if err := types.ValidateIngressHost(d.Name); err != nil {
			return &RejectedError{err}
		}
	}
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

// DeleteTemplate moves a definition to Deleted items.
func (p *Peer) DeleteTemplate(id string, at time.Time) error {
	return p.apply(cmdDeleteTemplate, deleteTemplate{ID: id, At: at})
}

// AddDeletedItem puts item in Deleted items, unless its name is already there
// or belongs to a definition.
func (p *Peer) AddDeletedItem(item types.DeletedItem) error {
	return p.apply(cmdAddDeletedItem, item)
}

// SchedulePurge sets when an item is purged, if not already set.
func (p *Peer) SchedulePurge(name string, at time.Time) error {
	return p.apply(cmdSchedulePurge, types.DeletedItem{Name: name, PurgeAt: at})
}

// RestoreDeletedItem takes an item out of Deleted items, bringing back its
// definition if it has one.
func (p *Peer) RestoreDeletedItem(name string) error {
	return p.apply(cmdRestoreDeletedItem, name)
}

// PurgeDeletedItem forgets an item and its secret record. The secrets in
// OpenBao must already be gone.
func (p *Peer) PurgeDeletedItem(name string) error {
	return p.apply(cmdPurgeDeletedItem, name)
}

// RecordSecrets notes names written for a service of a workload. An empty map
// records only that the service has an identity.
func (p *Peer) RecordSecrets(workload, service string, secrets map[string]types.SecretScope) error {
	return p.apply(cmdRecordSecrets, secretsChange{Name: workload, Service: service, Secrets: secrets})
}

// ForgetSecrets notes names removed from a service's path.
func (p *Peer) ForgetSecrets(workload, service string, names []string) error {
	return p.apply(cmdForgetSecrets, secretsChange{Name: workload, Service: service, Forget: names})
}

// RemoveSecretRecord forgets everything recorded for a workload.
func (p *Peer) RemoveSecretRecord(workload string) error {
	return p.apply(cmdRemoveSecretRecord, workload)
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

// SetIngressTLSPolicy stores the HTTPS ingress policy in the Raft log.
func (p *Peer) SetIngressTLSPolicy(policy types.IngressTLSPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	return p.apply(cmdSetIngressTLSPolicy, policy)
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

// ApplyAPIToken stores an API token (its hash, never the secret).
func (p *Peer) ApplyAPIToken(t types.APIToken) error {
	return p.apply(cmdApplyAPIToken, t)
}

// RemoveAPIToken revokes an API token.
func (p *Peer) RemoveAPIToken(id string) error {
	return p.apply(cmdRemoveAPIToken, id)
}

// NodeID is this node's ID in the cluster.
func (p *Peer) NodeID() string { return p.config.NodeID }

// PlanMeshCIDR says what SetMeshCIDR would do, writing nothing: the range in
// canonical form and the nodes that would be given a new subnet. It fails the
// way SetMeshCIDR would, including when the range cannot hold every node.
func (p *Peer) PlanMeshCIDR(cidr string) (string, map[string]types.Node, error) {
	prefix, err := meshcidr.Parse(cidr)
	if err != nil {
		return "", nil, &RejectedError{err: err}
	}
	moved, err := reassignMeshSubnets(prefix.String(), p.State().Nodes)
	if err != nil {
		return "", nil, &RejectedError{err: err}
	}
	return prefix.String(), moved, nil
}

// SetMeshCIDR sets the cluster's mesh range and moves every node that already
// has a mesh subnet into it. It returns the range in canonical form. The
// strict operator rules (size, reserved blocks) are checked here, before the
// command is written; an unchanged range causes no Raft write.
func (p *Peer) SetMeshCIDR(cidr string) (string, error) {
	prefix, err := meshcidr.Parse(cidr)
	if err != nil {
		return "", &RejectedError{err: err}
	}
	canonical := prefix.String()
	if p.State().MeshCIDR == canonical {
		return canonical, nil
	}
	if err := p.apply(cmdSetMeshCIDR, canonical); err != nil {
		return "", err
	}
	return canonical, nil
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
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	return p.raft.Shutdown().Error()
}

func (p *Peer) apply(t cmdType, payload any) error {
	if !p.IsLeader() {
		return fmt.Errorf("not the leader")
	}
	if required := requiredProtocol(t, payload); required > 0 {
		var removing []string
		if r, ok := payload.(removeNodes); ok {
			removing = r.IDs
		}
		if err := p.RequireProtocol(required, removing...); err != nil {
			return &RejectedError{err: err}
		}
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
