package raft

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/pkg/types"
)

type cmdType uint8

const (
	cmdApplyWorkload         cmdType = iota // add or update a workload in desired state
	cmdRemoveWorkload                       // remove a workload
	cmdRegisterNode                         // node joined or updated
	cmdAssignWorkload                       // scheduler assigned workload to a node
	cmdApplyIngress                         // add or update an ingress rule
	cmdRemoveIngress                        // remove an ingress rule
	cmdApplyService                         // add or update a service
	cmdRemoveService                        // remove a service
	cmdApplyDomain                          // add or update a domain (TLS cert store)
	cmdRemoveDomain                         // remove a domain
	cmdApplyUser                            // add or update a user account (AD allowlist entry)
	cmdRemoveUser                           // remove a user account
	cmdApplyRegistry                        // add or update a container registry
	cmdRemoveRegistry                       // remove a container registry
	cmdApplyTemplate                        // add or update a workload template
	cmdRemoveTemplate                       // remove a workload template
	cmdApplySecret                          // add or update a secret
	cmdRemoveSecret                         // remove a secret
	cmdSetOpenBaoConfig                     // store OpenBao connection config
	cmdApplyTrustedCA                       // add or update a trusted CA certificate
	cmdRemoveTrustedCA                      // remove a trusted CA certificate
	cmdApplyConfigValue                     // add or update a config value
	cmdRemoveConfigValue                    // remove a config value
	cmdApplyCronJob                         // add or update a cron job (also used for pause/resume)
	cmdRemoveCronJob                        // remove a cron job
	cmdClaimCronFiring                      // claim a (job, scheduled_at) firing — the uniqueness gate
	cmdMarkCronFiringRunning                // Claimed -> Running transition
	cmdApplyCronFiringResult                // -> terminal status (Succeeded/Failed/Lost) + prunes history
	cmdApplyHeadlessService                 // add or update a headless service (mesh DNS alias)
	cmdRemoveHeadlessService                // remove a headless service
	cmdSetIngressTLSPolicy                  // update the HTTPS ingress policy
	cmdDeleteTemplate                       // move a definition to Deleted items
	cmdAddDeletedItem                       // keep a removed workload's secrets in Deleted items
	cmdSchedulePurge                        // delete an item from Deleted items, after the retention period
	cmdRestoreDeletedItem                   // take an item back out of Deleted items
	cmdPurgeDeletedItem                     // forget an item and its secret record
	cmdRecordSecrets                        // note secret names written to OpenBao for a service
	cmdForgetSecrets                        // note secret names removed from OpenBao
	cmdRemoveSecretRecord                   // forget a workload's secret record

	cmdRemoveNode    // drop nodes and revoke their certificates
	cmdWriteWorkload // create or update a workload only if unchanged since read
	cmdCreateRelease // record a new release of an app
	cmdUpdateRelease // move a release to its next status
	cmdSetAppState   // detach an app, or mark it for removal
	cmdRemoveApp     // forget an app marked for removal

	cmdApplyAPIToken  // create an API token
	cmdRemoveAPIToken // revoke an API token

	cmdSetMeshCIDR // set the cluster mesh range and reassign every node's subnet

	cmdSetMTLS       // set the cluster's workload mTLS settings and CAs
	cmdSetMTLSPolicy // set or clear one service's mTLS policy

	cmdTypeCount // not a command; keep last
)

// cmdType values are persisted in the Raft log and in snapshots — new consts
// must always be appended just before cmdTypeCount, never inserted in the
// middle, or existing log entries would be replayed with the wrong meaning
// after an upgrade.

// nodeRegistration is the cmdRegisterNode payload. MeshUpdateOnly marks a
// narrow mesh-identity update; it is encoded alongside the flattened Node so
// that a pre-upgrade follower, which decodes the payload as a plain Node,
// applies the leader's full current copy of the node with the same result.
type nodeRegistration struct {
	types.Node
	MeshUpdateOnly     bool `json:"mesh_update_only,omitempty"`
	ProtocolUpdateOnly bool `json:"protocol_update_only,omitempty"`

	ResourcesUpdateOnly bool `json:"resources_update_only,omitempty"`
}

// removeNodes is the cmdRemoveNode payload.
type removeNodes struct {
	IDs []string  `json:"ids"`
	At  time.Time `json:"at"`
}

type command struct {
	Type cmdType         `json:"t"`
	Data json.RawMessage `json:"d"`
}

const (
	portPoolStart        uint32 = 30000
	portPoolEnd          uint32 = 32767
	svcPortPoolStart     uint32 = 40000
	svcPortPoolEnd       uint32 = 42767
	ingressPortPoolStart uint32 = 43000
	ingressPortPoolEnd   uint32 = 45767
)

// maxCronHistory bounds how many terminal (Succeeded/Failed/Lost) firing
// records are kept per cron job — enforced inline whenever a
// cmdApplyCronFiringResult is applied, since nothing prunes ClusterState
// maps automatically and every snapshot round-trips the whole struct.
const maxCronHistory = 50

// defaultMeshCIDR is what a cluster means by an unset or initial MeshCIDR. It
// is the range every cluster used before the range became settable, and it must
// not change: replaying an old log has to allocate exactly the subnets it did.
// New clusters get meshcidr.Default by an explicit cmdSetMeshCIDR before their
// first node registers; existing ones move with `ctl mesh set-cidr`. See
// docs/mesh-network.md.
const defaultMeshCIDR = meshcidr.Legacy

// ClusterState is the desired-state view maintained by the FSM.
type ClusterState struct {
	Workloads    map[string]types.Workload         `json:"workloads"`
	Nodes        map[string]types.Node             `json:"nodes"`
	IngressRules map[string]types.IngressRule      `json:"ingress_rules"`
	Services     map[string]types.Service          `json:"services"`
	Domains      map[string]types.Domain           `json:"domains"`
	Users        map[string]types.User             `json:"users"`
	Registries   map[string]types.Registry         `json:"registries"`
	Templates    map[string]types.WorkloadTemplate `json:"templates"`
	Secrets      map[string]types.Secret           `json:"secrets"`
	ConfigValues map[string]types.ConfigValue      `json:"config_values"`
	TrustedCAs   map[string]types.TrustedCA        `json:"trusted_cas"`
	APITokens    map[string]types.APIToken         `json:"api_tokens"`
	CronJobs     map[string]types.CronJobSpec      `json:"cron_jobs"`
	CronFirings  map[string]types.CronFiring       `json:"cron_firings"`
	// HeadlessServices are mesh DNS aliases. Pre-upgrade followers ignore
	// their commands, so aliases are served only by upgraded nodes.
	HeadlessServices map[string]types.HeadlessService `json:"headless_services"`
	OpenBaoConfig    *types.OpenBaoConfig             `json:"openbao_config,omitempty"`
	NextPort         uint32                           `json:"next_port"`         // container port pool
	NextServicePort  uint32                           `json:"next_service_port"` // service port pool
	MeshCIDR         string                           `json:"mesh_cidr"`         // cluster mesh range; leader carves a /24 per node
	IngressTLSPolicy *types.IngressTLSPolicy          `json:"ingress_tls_policy,omitempty"`
	DeletedItems     map[string]types.DeletedItem     `json:"deleted_items,omitempty"`  // by name
	SecretRecords    map[string]types.SecretRecord    `json:"secret_records,omitempty"` // by workload name
	// RevokedCerts holds the certificates of removed nodes, by fingerprint.
	// They are never trusted or registered again.
	RevokedCerts map[string]types.RevokedNode `json:"revoked_certs,omitempty"`
	Apps         map[string]types.App         `json:"apps,omitempty"` // by name

	MTLS         *types.MTLSSettings         `json:"mtls,omitempty"`
	MTLSPolicies map[string]types.MTLSPolicy `json:"mtls_policies,omitempty"` // by service identity
	MTLSAudit    []types.MTLSAuditEntry      `json:"mtls_audit,omitempty"`
}

func newClusterState() ClusterState {
	return ClusterState{
		Workloads:        make(map[string]types.Workload),
		Nodes:            make(map[string]types.Node),
		IngressRules:     make(map[string]types.IngressRule),
		Services:         make(map[string]types.Service),
		Domains:          make(map[string]types.Domain),
		Users:            make(map[string]types.User),
		Registries:       make(map[string]types.Registry),
		NextPort:         portPoolStart,
		NextServicePort:  svcPortPoolStart,
		Templates:        make(map[string]types.WorkloadTemplate),
		Secrets:          make(map[string]types.Secret),
		ConfigValues:     make(map[string]types.ConfigValue),
		TrustedCAs:       make(map[string]types.TrustedCA),
		APITokens:        make(map[string]types.APIToken),
		CronJobs:         make(map[string]types.CronJobSpec),
		CronFirings:      make(map[string]types.CronFiring),
		HeadlessServices: make(map[string]types.HeadlessService),
		MeshCIDR:         defaultMeshCIDR,
	}
}

// scanFreePort returns the lowest port in [start, end] not present in inUse,
// or 0 if the range is fully exhausted.
func scanFreePort(inUse map[uint32]bool, start, end uint32) uint32 {
	for p := start; p <= end; p++ {
		if !inUse[p] {
			return p
		}
	}
	return 0
}

// allocMeshSubnet returns the lowest /24 within cidr that is not present in
// inUse (keyed by canonical "a.b.c.0/24" string), together with that subnet's
// first host address (".1") to use as the node's mesh address. cidr must be an
// IPv4 prefix of /24 or larger. Returns an error if cidr is invalid or every
// /24 is taken.
func allocMeshSubnet(cidr string, inUse map[string]bool) (subnet, addr string, err error) {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", "", fmt.Errorf("parse mesh CIDR %q: %w", cidr, err)
	}
	p = p.Masked()
	if !p.Addr().Is4() {
		return "", "", fmt.Errorf("mesh CIDR %q must be IPv4", cidr)
	}
	if p.Bits() > 24 {
		return "", "", fmt.Errorf("mesh CIDR %q must be /24 or larger", cidr)
	}
	blocks := 1 << (24 - p.Bits())
	cur := p.Addr() // network address, already aligned to <=/24
	for range blocks {
		sn := netip.PrefixFrom(cur, 24).String()
		if !inUse[sn] {
			return sn, cur.Next().String(), nil
		}
		cur = nextSlash24(cur)
	}
	return "", "", fmt.Errorf("mesh CIDR %q exhausted: no free /24", cidr)
}

// reassignMeshSubnets allocates every node that has a mesh subnet a new /24 from
// cidr and returns the changed nodes, leaving nodes untouched. Nodes are taken
// in ID order so every replica reaches the same answer. It fails, changing
// nothing, when cidr cannot hold them all.
func reassignMeshSubnets(cidr string, nodes map[string]types.Node) (map[string]types.Node, error) {
	var ids []string
	for id, n := range nodes {
		if n.MeshSubnet != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	inUse := make(map[string]bool, len(ids))
	moved := make(map[string]types.Node, len(ids))
	for _, id := range ids {
		subnet, addr, err := allocMeshSubnet(cidr, inUse)
		if err != nil {
			return nil, fmt.Errorf("reassign mesh subnet for node %s: %w", id, err)
		}
		inUse[subnet] = true
		n := nodes[id]
		n.MeshSubnet, n.MeshAddr = subnet, addr
		moved[id] = n
	}
	return moved, nil
}

// nextSlash24 returns the address 256 higher than a (the base of the next /24).
func nextSlash24(a netip.Addr) netip.Addr {
	b := a.As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v += 256
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// fsm owns state exclusively: Apply mutates it in place and it is never handed
// out. Readers get published, a deep copy made lazily on the first State()
// call after a change and then shared by every reader until the next change.
type fsm struct {
	mu        sync.RWMutex
	state     ClusterState
	published *ClusterState // nil when state changed since the last copy
}

func newFSM() *fsm {
	return &fsm{state: newClusterState()}
}

// Apply is called by the Raft library once a log entry is committed.
func (f *fsm) Apply(l *raft.Log) any {
	var cmd command
	if err := json.Unmarshal(l.Data, &cmd); err != nil {
		return fmt.Errorf("unmarshal command: %w", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.published = nil

	switch cmd.Type {
	case cmdApplyWorkload, cmdWriteWorkload:
		var wl types.Workload
		if cmd.Type == cmdWriteWorkload {
			var w workloadWrite
			if err := json.Unmarshal(cmd.Data, &w); err != nil {
				return err
			}
			wl = w.Workload
			existing, ok := f.state.Workloads[wl.ID]
			if ok == w.Create || (ok && existing.Revision != wl.Revision) {
				return fmt.Errorf("workload %s: %w", wl.ID, ErrStaleWorkload)
			}
			// The log index is the same on every member and never repeats,
			// even for a replica removed and created again under one ID.
			wl.Revision = l.Index
		} else if err := json.Unmarshal(cmd.Data, &wl); err != nil {
			return err
		}
		// Removal is one-way: a writer holding an older snapshot (e.g. a
		// reconciler placing the workload) must not resurrect it.
		if existing, ok := f.state.Workloads[wl.ID]; ok && existing.Phase == types.PhaseRemoving && wl.Phase != types.PhaseRemoving {
			return fmt.Errorf("workload %s is being removed", wl.ID)
		}
		// Auto-assign host ports, scanning the full pool so freed ports are reused.
		if wl.Kind == types.KindContainer && wl.Container != nil {
			inUse := make(map[uint32]bool)
			for id, existing := range f.state.Workloads {
				if id == wl.ID {
					continue // exclude self (update case)
				}
				for _, pa := range existing.PortAllocations {
					inUse[pa.AllocatedPort] = true
				}
			}
			assigned := make(map[uint32]bool)
			for _, pa := range wl.PortAllocations {
				assigned[pa.ContainerPort] = true
				inUse[pa.AllocatedPort] = true
			}
			for _, pm := range wl.Container.Ports {
				if assigned[pm.ContainerPort] {
					continue
				}
				port := scanFreePort(inUse, portPoolStart, portPoolEnd)
				if port == 0 {
					return fmt.Errorf("container port pool exhausted")
				}
				inUse[port] = true
				wl.PortAllocations = append(wl.PortAllocations, types.PortAllocation{
					ContainerPort: pm.ContainerPort,
					AllocatedPort: port,
					Protocol:      pm.Protocol,
				})
			}
		}
		// For stacks, parse container ports from the compose YAML and auto-assign
		// AllocatedPorts from the pool — same logic as container workloads.
		// The agent rewrites the YAML at deploy time to bind each container port
		// to 127.0.0.1:AllocatedPort so nerdctl uses the orchestrator-managed ports.
		if wl.Kind == types.KindStack && wl.Stack != nil {
			inUse := make(map[uint32]bool)
			for id, existing := range f.state.Workloads {
				if id == wl.ID {
					continue
				}
				for _, pa := range existing.PortAllocations {
					inUse[pa.AllocatedPort] = true
				}
			}
			// Count how many allocations already exist per container port.
			existing := make(map[uint32]int)
			for _, pa := range wl.PortAllocations {
				existing[pa.ContainerPort]++
				inUse[pa.AllocatedPort] = true
			}
			// Allocate one host port per port declaration. Each occurrence of a
			// container port across different services gets its own loopback binding.
			seen := make(map[uint32]int)
			for _, cp := range parseComposeContainerPorts(wl.Stack.ComposeYAML) {
				seen[cp.ContainerPort]++
				if seen[cp.ContainerPort] <= existing[cp.ContainerPort] {
					continue // this occurrence already has an allocation
				}
				port := scanFreePort(inUse, portPoolStart, portPoolEnd)
				if port == 0 {
					return fmt.Errorf("container port pool exhausted")
				}
				inUse[port] = true
				wl.PortAllocations = append(wl.PortAllocations, types.PortAllocation{
					ContainerPort: cp.ContainerPort,
					AllocatedPort: port,
					Protocol:      cp.Protocol,
				})
			}
		}
		f.state.Workloads[wl.ID] = wl

	case cmdCreateRelease:
		if err := f.applyCreateRelease(cmd.Data); err != nil {
			return err
		}

	case cmdUpdateRelease:
		if err := f.applyUpdateRelease(cmd.Data); err != nil {
			return err
		}

	case cmdSetAppState:
		if err := f.applySetAppState(cmd.Data); err != nil {
			return err
		}

	case cmdApplyAPIToken:
		var t types.APIToken
		if err := json.Unmarshal(cmd.Data, &t); err != nil {
			return err
		}
		if f.state.APITokens == nil {
			f.state.APITokens = make(map[string]types.APIToken)
		}
		f.state.APITokens[t.ID] = t

	case cmdRemoveAPIToken:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.APITokens, id)

	case cmdSetMeshCIDR:
		var cidr string
		if err := json.Unmarshal(cmd.Data, &cidr); err != nil {
			return err
		}
		// Only what allocation needs is checked here: this runs again on every
		// replay, so it must not depend on policy that may change. Peer.SetMeshCIDR
		// applies the strict rules before the command is written.
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			return fmt.Errorf("mesh CIDR %q: %w", cidr, err)
		}
		canonical := p.Masked().String()
		if f.state.MeshCIDR == canonical {
			break
		}
		moved, err := reassignMeshSubnets(canonical, f.state.Nodes)
		if err != nil {
			return err
		}
		f.state.MeshCIDR = canonical
		for id, n := range moved {
			f.state.Nodes[id] = n
		}

	case cmdRemoveApp:
		var name string
		if err := json.Unmarshal(cmd.Data, &name); err != nil {
			return err
		}
		if app, ok := f.state.Apps[name]; ok && app.Removing {
			delete(f.state.Apps, name)
		}

	case cmdRemoveWorkload:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Workloads, id)

	case cmdRegisterNode:
		var payload nodeRegistration
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			return err
		}
		n := payload.Node
		if _, revoked := f.state.RevokedCerts[certFingerprint(n.TLSCert)]; revoked && len(n.TLSCert) > 0 {
			return fmt.Errorf("node %s uses the certificate of a removed node", n.ID)
		}
		if payload.ProtocolUpdateOnly {
			existing, ok := f.state.Nodes[n.ID]
			if !ok {
				return fmt.Errorf("protocol version update for unregistered node %s", n.ID)
			}
			existing.ProtocolVersion = n.ProtocolVersion
			f.state.Nodes[n.ID] = existing
			break
		}
		if payload.ResourcesUpdateOnly {
			existing, ok := f.state.Nodes[n.ID]
			if !ok {
				return fmt.Errorf("resources update for unregistered node %s", n.ID)
			}
			existing.Resources = n.Resources
			f.state.Nodes[n.ID] = existing
			break
		}
		if payload.MeshUpdateOnly {
			// Narrow update: only the node-reported mesh identity changes, so
			// a concurrent drain or re-registration is never overwritten.
			existing, ok := f.state.Nodes[n.ID]
			if !ok {
				return fmt.Errorf("mesh identity update for unregistered node %s", n.ID)
			}
			existing.MeshPubKey = n.MeshPubKey
			existing.MeshEndpoint = n.MeshEndpoint
			f.state.Nodes[n.ID] = existing
			break
		}
		// Assign (or preserve) the leader-controlled mesh subnet. The subnet must
		// stay stable across re-registration, so an existing assignment always wins
		// over whatever the (re-)registering node sent. Node-provided fields
		// (MeshPubKey/MeshEndpoint) come from n and are kept as-is.
		if existing, ok := f.state.Nodes[n.ID]; ok && existing.MeshSubnet != "" {
			n.MeshSubnet = existing.MeshSubnet
			n.MeshAddr = existing.MeshAddr
		} else if n.MeshSubnet == "" {
			inUse := make(map[string]bool)
			for id, other := range f.state.Nodes {
				if id != n.ID && other.MeshSubnet != "" {
					inUse[other.MeshSubnet] = true
				}
			}
			cidr := f.state.MeshCIDR
			if cidr == "" {
				cidr = defaultMeshCIDR
			}
			subnet, addr, err := allocMeshSubnet(cidr, inUse)
			if err != nil {
				return fmt.Errorf("allocate mesh subnet for node %s: %w", n.ID, err)
			}
			n.MeshSubnet = subnet
			n.MeshAddr = addr
		}
		f.state.Nodes[n.ID] = n

	case cmdAssignWorkload:
		var payload struct {
			WorkloadID string `json:"wid"`
			NodeID     string `json:"nid"`
		}
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			return err
		}
		if wl, ok := f.state.Workloads[payload.WorkloadID]; ok {
			if wl.Phase == types.PhaseRemoving {
				return fmt.Errorf("workload %s is being removed", wl.ID)
			}
			wl.NodeID = payload.NodeID
			wl.Phase = types.PhaseScheduled
			f.state.Workloads[payload.WorkloadID] = wl
		}

	case cmdApplyIngress:
		var rule types.IngressRule
		if err := json.Unmarshal(cmd.Data, &rule); err != nil {
			return err
		}
		if rule.ResponseTimeoutSeconds > 86400 {
			return fmt.Errorf("response timeout must be at most 86400 seconds")
		}
		if f.state.IngressRules == nil {
			f.state.IngressRules = make(map[string]types.IngressRule)
		}
		if f.svcNameTaken(rule.Name, rule.ID) {
			return fmt.Errorf("name %q already in use by another service or web service (svc.local names must be unique)", rule.Name)
		}
		slog.Info("fsm: applying ingress rule",
			"id", rule.ID, "fqdn", rule.ContainerFQDN, "container_port", rule.ContainerPort, "system_port", rule.SystemPort)
		// Auto-assign system port from the ingress pool on first creation.
		if rule.SystemPort == 0 {
			inUse := make(map[uint32]bool)
			for _, r := range f.state.IngressRules {
				if r.SystemPort > 0 {
					inUse[r.SystemPort] = true
				}
			}
			port := scanFreePort(inUse, ingressPortPoolStart, ingressPortPoolEnd)
			if port == 0 {
				return fmt.Errorf("ingress port pool exhausted")
			}
			rule.SystemPort = port
		}
		slog.Info("fsm: ingress rule committed", "id", rule.ID, "system_port", rule.SystemPort)
		f.state.IngressRules[rule.ID] = rule

	case cmdRemoveIngress:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.IngressRules, id)

	case cmdApplyService:
		var svc types.Service
		if err := json.Unmarshal(cmd.Data, &svc); err != nil {
			return err
		}
		if f.state.Services == nil {
			f.state.Services = make(map[string]types.Service)
		}
		if f.svcNameTaken(svc.Name, svc.ID) {
			return fmt.Errorf("name %q already in use by another service or web service (svc.local names must be unique)", svc.Name)
		}
		slog.Info("fsm: applying service",
			"id", svc.ID, "name", svc.Name, "fqdn", svc.ContainerFQDN, "container_port", svc.ContainerPort, "system_port", svc.SystemPort)
		// Auto-assign system port on first creation (SystemPort == 0).
		if svc.SystemPort == 0 {
			inUse := make(map[uint32]bool)
			for _, existing := range f.state.Services {
				if existing.SystemPort > 0 {
					inUse[existing.SystemPort] = true
				}
			}
			port := scanFreePort(inUse, svcPortPoolStart, svcPortPoolEnd)
			if port == 0 {
				return fmt.Errorf("service port pool exhausted")
			}
			svc.SystemPort = port
		}
		slog.Info("fsm: service committed", "id", svc.ID, "name", svc.Name, "system_port", svc.SystemPort)
		f.state.Services[svc.ID] = svc

	case cmdRemoveService:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Services, id)

	case cmdApplyDomain:
		var d types.Domain
		if err := json.Unmarshal(cmd.Data, &d); err != nil {
			return err
		}
		if f.state.Domains == nil {
			f.state.Domains = make(map[string]types.Domain)
		}
		for _, existing := range f.state.Domains {
			if existing.Name == d.Name && existing.ID != d.ID {
				return fmt.Errorf("domain name %q already exists", d.Name)
			}
		}
		f.state.Domains[d.ID] = d

	case cmdRemoveDomain:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Domains, id)

	case cmdApplyUser:
		var u types.User
		if err := json.Unmarshal(cmd.Data, &u); err != nil {
			return err
		}
		if f.state.Users == nil {
			f.state.Users = make(map[string]types.User)
		}
		for _, existing := range f.state.Users {
			if existing.Username == u.Username && existing.ID != u.ID {
				return fmt.Errorf("username %q already exists", u.Username)
			}
		}
		f.state.Users[u.ID] = u

	case cmdRemoveUser:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Users, id)

	case cmdApplyRegistry:
		var r types.Registry
		if err := json.Unmarshal(cmd.Data, &r); err != nil {
			return err
		}
		if f.state.Registries == nil {
			f.state.Registries = make(map[string]types.Registry)
		}
		for _, existing := range f.state.Registries {
			if existing.Name == r.Name && existing.ID != r.ID {
				return fmt.Errorf("registry name %q already exists", r.Name)
			}
		}
		f.state.Registries[r.ID] = r

	case cmdRemoveRegistry:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Registries, id)

	case cmdApplyTemplate:
		var t types.WorkloadTemplate
		if err := json.Unmarshal(cmd.Data, &t); err != nil {
			return err
		}
		if f.state.Templates == nil {
			f.state.Templates = make(map[string]types.WorkloadTemplate)
		}
		for _, existing := range f.state.Templates {
			if existing.Name == t.Name && existing.ID != t.ID {
				return fmt.Errorf("template name %q already exists", t.Name)
			}
		}
		// A new definition must not inherit a deleted one's secrets.
		if _, held := f.state.DeletedItems[t.Name]; held {
			return fmt.Errorf("name %q is held by an item in Deleted items; restore it, or choose another name", t.Name)
		}
		// Workload secrets cannot be read back, so they cannot follow a rename.
		if old, ok := f.state.Templates[t.ID]; ok && old.Name != t.Name &&
			(f.state.SecretRecords[old.Name].HasOwnSecrets() || declaresOwnSecrets(old)) {
			return fmt.Errorf("cannot rename %q: it has workload secrets, which cannot be moved to a new name", old.Name)
		}
		f.state.Templates[t.ID] = t

	case cmdDeleteTemplate, cmdAddDeletedItem, cmdSchedulePurge, cmdRestoreDeletedItem, cmdPurgeDeletedItem,
		cmdRecordSecrets, cmdForgetSecrets, cmdRemoveSecretRecord:
		return f.applyLifetime(cmd)

	case cmdRemoveTemplate:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Templates, id)

	case cmdApplySecret:
		var s types.Secret
		if err := json.Unmarshal(cmd.Data, &s); err != nil {
			return err
		}
		if f.state.Secrets == nil {
			f.state.Secrets = make(map[string]types.Secret)
		}
		for _, existing := range f.state.Secrets {
			if existing.Name == s.Name && existing.ID != s.ID {
				return fmt.Errorf("secret name %q already exists", s.Name)
			}
		}
		f.state.Secrets[s.ID] = s

	case cmdRemoveSecret:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.Secrets, id)

	case cmdSetOpenBaoConfig:
		var cfg types.OpenBaoConfig
		if err := json.Unmarshal(cmd.Data, &cfg); err != nil {
			return err
		}
		f.state.OpenBaoConfig = &cfg

	case cmdApplyTrustedCA:
		var ca types.TrustedCA
		if err := json.Unmarshal(cmd.Data, &ca); err != nil {
			return err
		}
		if f.state.TrustedCAs == nil {
			f.state.TrustedCAs = make(map[string]types.TrustedCA)
		}
		for _, existing := range f.state.TrustedCAs {
			if existing.Label == ca.Label && existing.ID != ca.ID {
				return fmt.Errorf("trusted CA label %q already exists", ca.Label)
			}
		}
		f.state.TrustedCAs[ca.ID] = ca

	case cmdRemoveTrustedCA:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.TrustedCAs, id)

	case cmdApplyConfigValue:
		var cv types.ConfigValue
		if err := json.Unmarshal(cmd.Data, &cv); err != nil {
			return err
		}
		if f.state.ConfigValues == nil {
			f.state.ConfigValues = make(map[string]types.ConfigValue)
		}
		for _, existing := range f.state.ConfigValues {
			if existing.Name == cv.Name && existing.ID != cv.ID {
				return fmt.Errorf("config value name %q already exists", cv.Name)
			}
		}
		f.state.ConfigValues[cv.ID] = cv

	case cmdRemoveConfigValue:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.ConfigValues, id)

	case cmdApplyCronJob:
		var job types.CronJobSpec
		if err := json.Unmarshal(cmd.Data, &job); err != nil {
			return err
		}
		if f.state.CronJobs == nil {
			f.state.CronJobs = make(map[string]types.CronJobSpec)
		}
		for _, existing := range f.state.CronJobs {
			if existing.Name == job.Name && existing.ID != job.ID {
				return fmt.Errorf("cron job name %q already exists", job.Name)
			}
		}
		f.state.CronJobs[job.ID] = job

	case cmdRemoveCronJob:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		// Existing CronFirings for this job are left in place as historical
		// record rather than cascade-deleted — harmless if orphaned, and
		// simplest.
		delete(f.state.CronJobs, id)

	case cmdClaimCronFiring:
		var fr types.CronFiring
		if err := json.Unmarshal(cmd.Data, &fr); err != nil {
			return err
		}
		if f.state.CronFirings == nil {
			f.state.CronFirings = make(map[string]types.CronFiring)
		}
		// A prior Lost or Failed firing for the same (JobID, ScheduledAt)
		// does not block a new claim — that's how at-least-once retry
		// works. Only an existing Claimed/Running/Succeeded firing for the
		// same key is a real conflict.
		attempt := 1
		for _, existing := range f.state.CronFirings {
			if existing.JobID != fr.JobID || !existing.ScheduledAt.Equal(fr.ScheduledAt) || existing.ID == fr.ID {
				continue
			}
			attempt++
			switch existing.Status {
			case types.FiringClaimed, types.FiringRunning, types.FiringSucceeded:
				return fmt.Errorf("firing for job %q at %s already claimed, running, or succeeded", fr.JobID, fr.ScheduledAt)
			}
		}
		fr.Attempt = attempt
		fr.Status = types.FiringClaimed // a claim always starts the lifecycle
		f.state.CronFirings[fr.ID] = fr

	case cmdMarkCronFiringRunning:
		var payload types.CronFiring
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			return err
		}
		existing, ok := f.state.CronFirings[payload.ID]
		if !ok {
			return fmt.Errorf("cron firing %q not found", payload.ID)
		}
		if existing.Status != types.FiringClaimed && existing.Status != types.FiringRunning {
			return fmt.Errorf("cron firing %q is already %s", payload.ID, existing.Status)
		}
		existing.Status = types.FiringRunning
		existing.StartedAt = payload.StartedAt
		f.state.CronFirings[existing.ID] = existing

	case cmdApplyCronFiringResult:
		var payload types.CronFiring
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			return err
		}
		existing, ok := f.state.CronFirings[payload.ID]
		if !ok {
			return fmt.Errorf("cron firing %q not found", payload.ID)
		}
		// A terminal firing is final: a late result (a deposed leader's, or
		// a recovery racing the original run) must not rewrite it. Each
		// attempt has its own firing ID, so this also keeps attempt 1's
		// result off attempt 2.
		if existing.Status != types.FiringClaimed && existing.Status != types.FiringRunning {
			return fmt.Errorf("cron firing %q is already %s", payload.ID, existing.Status)
		}
		switch payload.Status {
		case types.FiringSucceeded, types.FiringFailed, types.FiringLost:
		default:
			return fmt.Errorf("cron firing result for %q has non-terminal status %s", payload.ID, payload.Status)
		}
		existing.Status = payload.Status
		existing.ExitCode = payload.ExitCode
		existing.DurationMS = payload.DurationMS
		existing.OutputTail = payload.OutputTail
		existing.Error = payload.Error
		existing.FinishedAt = payload.FinishedAt
		f.state.CronFirings[existing.ID] = existing

		// Bounded history: gather this job's terminal firings, oldest-first
		// by (ScheduledAt, Attempt, ID), and delete the overflow beyond maxCronHistory in
		// this same Apply pass — the first bounded/pruned history pattern
		// in this FSM, since unbounded growth here would make every
		// snapshot bigger and slower to marshal/unmarshal.
		var terminal []types.CronFiring
		for _, fr := range f.state.CronFirings {
			if fr.JobID != existing.JobID {
				continue
			}
			switch fr.Status {
			case types.FiringSucceeded, types.FiringFailed, types.FiringLost:
				terminal = append(terminal, fr)
			}
		}
		if len(terminal) > maxCronHistory {
			// Every peer must delete the same firings, so the order must be
			// total: retries share ScheduledAt, and terminal was gathered in
			// map-iteration order, which differs per peer.
			sort.Slice(terminal, func(i, j int) bool {
				a, b := terminal[i], terminal[j]
				if !a.ScheduledAt.Equal(b.ScheduledAt) {
					return a.ScheduledAt.Before(b.ScheduledAt)
				}
				if a.Attempt != b.Attempt {
					return a.Attempt < b.Attempt
				}
				return a.ID < b.ID
			})
			for _, victim := range terminal[:len(terminal)-maxCronHistory] {
				delete(f.state.CronFirings, victim.ID)
			}
		}

	case cmdApplyHeadlessService:
		var hs types.HeadlessService
		if err := json.Unmarshal(cmd.Data, &hs); err != nil {
			return err
		}
		if f.state.HeadlessServices == nil {
			f.state.HeadlessServices = make(map[string]types.HeadlessService)
		}
		for id, other := range f.state.HeadlessServices {
			if id != hs.ID && strings.EqualFold(other.Name, hs.Name) {
				return fmt.Errorf("headless service name %q already exists", hs.Name)
			}
		}
		f.state.HeadlessServices[hs.ID] = hs

	case cmdRemoveHeadlessService:
		var id string
		if err := json.Unmarshal(cmd.Data, &id); err != nil {
			return err
		}
		delete(f.state.HeadlessServices, id)

	case cmdSetIngressTLSPolicy:
		var policy types.IngressTLSPolicy
		if err := json.Unmarshal(cmd.Data, &policy); err != nil {
			return err
		}
		if err := policy.Validate(); err != nil {
			return err
		}
		f.state.IngressTLSPolicy = &policy

	case cmdSetMTLS:
		var p mtlsSettingsChange
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			return err
		}
		return f.setMTLS(p)

	case cmdSetMTLSPolicy:
		var p mtlsPolicyChange
		if err := json.Unmarshal(cmd.Data, &p); err != nil {
			return err
		}
		return f.setMTLSPolicy(p)

	case cmdRemoveNode:
		var payload removeNodes
		if err := json.Unmarshal(cmd.Data, &payload); err != nil {
			return err
		}
		if f.state.RevokedCerts == nil {
			f.state.RevokedCerts = make(map[string]types.RevokedNode)
		}
		for _, id := range payload.IDs {
			if n, ok := f.state.Nodes[id]; ok && len(n.TLSCert) > 0 {
				f.state.RevokedCerts[certFingerprint(n.TLSCert)] = types.RevokedNode{NodeID: id, RemovedAt: payload.At}
			}
			delete(f.state.Nodes, id)
		}

	default:
		// A newer leader wrote a command this build does not know. Skipping
		// it would leave this node's state silently different from the rest
		// of the cluster, so stop until the node is upgraded.
		panic(fmt.Sprintf("raft: unknown command type %d at log index %d: this node is older than the cluster; upgrade it", cmd.Type, l.Index))
	}
	return nil
}

// svcNameTaken reports whether name (case-insensitive) is already used by a
// Service or IngressRule other than excludeID. Both types register into the
// same svc.local DNS namespace in proxyd, so their names must not collide.
// An empty name never collides — IngressRule.Name is optional.
func (f *fsm) svcNameTaken(name, excludeID string) bool {
	if name == "" {
		return false
	}
	lname := strings.ToLower(name)
	for id, svc := range f.state.Services {
		if id != excludeID && strings.ToLower(svc.Name) == lname {
			return true
		}
	}
	for id, rule := range f.state.IngressRules {
		if id != excludeID && strings.ToLower(rule.Name) == lname {
			return true
		}
	}
	return false
}

// revoked reports whether der belongs to a removed node, without copying state.
func (f *fsm) revoked(der []byte) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	_, ok := f.state.RevokedCerts[certFingerprint(der)]
	return ok
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	data, err := json.Marshal(f.state)
	if err != nil {
		return nil, err
	}
	return &fsmSnapshot{data: data}, nil
}

func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	var state ClusterState
	if err := json.NewDecoder(rc).Decode(&state); err != nil {
		return err
	}
	f.mu.Lock()
	f.state = state
	f.published = nil
	f.mu.Unlock()
	return nil
}

// State returns a snapshot of the current cluster state that later commands
// never change, and whose mutation can never reach the FSM.
//
// The snapshot is shared with other readers of the same state version, so
// callers must treat it as read-only: writing to it would race with, and be
// visible to, those other readers. Callers that need a private mutable copy
// should use ClusterState.Clone.
func (f *fsm) State() ClusterState {
	f.mu.RLock()
	p := f.published
	f.mu.RUnlock()
	if p != nil {
		return *p
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.published == nil {
		c := deepCopy(f.state)
		f.published = &c
	}
	return *f.published
}

// Clone returns a deep copy of s that shares no maps, slices or pointers with
// it, for callers that need to modify a snapshot returned by State.
func (s ClusterState) Clone() ClusterState {
	return deepCopy(s)
}

type fsmSnapshot struct {
	data []byte
}

func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	if _, err := sink.Write(s.data); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() {}
