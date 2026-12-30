package types

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

type WorkloadPhase int32

const (
	PhaseUnspecified WorkloadPhase = iota
	PhasePending
	PhaseScheduled
	PhaseRunning
	PhaseStopped
	PhaseFailed
	// PhaseRemoving marks a workload whose removal was requested. Its record
	// stays until runtime teardown succeeds; the reconciler retries it and
	// nothing moves it back to another phase.
	PhaseRemoving
)

func (p WorkloadPhase) String() string {
	switch p {
	case PhasePending:
		return "pending"
	case PhaseScheduled:
		return "scheduled"
	case PhaseRunning:
		return "running"
	case PhaseStopped:
		return "stopped"
	case PhaseFailed:
		return "failed"
	case PhaseRemoving:
		return "removing"
	default:
		return "unknown"
	}
}

type WorkloadKind int

const (
	KindContainer WorkloadKind = iota
	KindStack
)

type ContainerSpec struct {
	Name             string            `yaml:"name"`
	Image            string            `yaml:"image"`
	Command          []string          `yaml:"command,omitempty"`
	Env              []string          `yaml:"env,omitempty"` // KEY=VALUE pairs
	Ports            []PortMapping     `yaml:"ports,omitempty"`
	Volumes          []VolumeMount     `yaml:"volumes,omitempty"`
	Labels           map[string]string `yaml:"labels,omitempty"`
	Namespace        string            `yaml:"namespace,omitempty"`         // nerdctl namespace; defaults to "orchestrator"
	SecretRefs       map[string]string `yaml:"secret_refs,omitempty"`       // env_var_name → secret_name; resolved at placement
	ConfigRefs       map[string]string `yaml:"config_refs,omitempty"`       // env_var_name → config_name; resolved at placement (plaintext, no OpenBao)
	Replicas         int               `yaml:"replicas,omitempty"`          // desired replica count; 0 or 1 = single instance
	InsecureRegistry bool              `yaml:"insecure_registry,omitempty"` // pass --insecure-registry to nerdctl (plain-HTTP or self-signed registries)
	RestartPolicy    RestartPolicy     `yaml:"restart_policy,omitempty"`    // what the reconciler does when the container exits; "" = always
	Relocatable      bool              `yaml:"relocatable,omitempty"`       // may move to another node despite declaring volumes (see Workload.HasVolumes)

	// Secrets declares per-service secret files; SecretOwners gives each
	// service's "uid[:gid]" when the image does not (key "" for a container).
	// Both stay out of the JSON when empty so SpecHash is unchanged.
	Secrets      []ServiceSecret   `yaml:"secrets,omitempty" json:",omitempty"`
	SecretOwners map[string]string `yaml:"secret_owners,omitempty" json:",omitempty"`

	// CPUMillis (thousandths of a CPU) and MemoryBytes limit each instance and
	// are reserved for it on its node; 0 means no limit. Both stay out of the
	// JSON when unset so SpecHash is unchanged.
	CPUMillis   uint32 `yaml:"cpu_millis,omitempty" json:",omitempty"`
	MemoryBytes uint64 `yaml:"memory_bytes,omitempty" json:",omitempty"`
}

// RestartPolicy says what the reconciler does when a container exits. It is
// enforced by the reconciler, not nerdctl's restart monitor, so it behaves
// the same on every node.
type RestartPolicy string

const (
	RestartAlways    RestartPolicy = "always"     // restart in place whatever the exit code (the default)
	RestartOnFailure RestartPolicy = "on-failure" // restart on a non-zero exit; a clean exit stops the workload
	RestartNever     RestartPolicy = "never"      // any exit stops the workload
)

// Effective returns the policy with "" resolved to the default.
func (p RestartPolicy) Effective() RestartPolicy {
	if p == "" {
		return RestartAlways
	}
	return p
}

// Validate rejects anything but "", always, on-failure and never.
func (p RestartPolicy) Validate() error {
	switch p {
	case "", RestartAlways, RestartOnFailure, RestartNever:
		return nil
	}
	return fmt.Errorf("unknown restart policy %q; valid: always|on-failure|never", p)
}

// RestartsAfter reports whether a container that exited with exitCode is
// restarted under p.
func (p RestartPolicy) RestartsAfter(exitCode int) bool {
	switch p.Effective() {
	case RestartOnFailure:
		return exitCode != 0
	case RestartNever:
		return false
	}
	return true
}

type ComposeStackSpec struct {
	Name             string               `yaml:"name"`
	ComposeYAML      string               `yaml:"compose_yaml"`                // inline compose file content
	SecretRefs       map[string]string    `yaml:"secret_refs,omitempty"`       // env_var_name → secret_name; resolved at placement
	ConfigRefs       map[string]string    `yaml:"config_refs,omitempty"`       // env_var_name → config_name; resolved at placement (plaintext, no OpenBao)
	SecretMounts     []ComposeSecretMount `yaml:"secret_mounts,omitempty"`     // per-service file-mounted secrets; resolved at placement
	ConfigMounts     []ComposeConfigMount `yaml:"config_mounts,omitempty"`     // per-service file-mounted configs; resolved at placement
	ResolvedEnv      []string             `yaml:"-"`                           // runtime only; never exported
	Replicas         int                  `yaml:"replicas,omitempty"`          // desired replica count; 0 or 1 = single instance
	InsecureRegistry bool                 `yaml:"insecure_registry,omitempty"` // pass --insecure-registry to nerdctl (plain-HTTP or self-signed registries)
	Relocatable      bool                 `yaml:"relocatable,omitempty"`       // may move to another node despite declaring volumes (see Workload.HasVolumes)

	// See ContainerSpec.Secrets.
	Secrets      []ServiceSecret   `yaml:"secrets,omitempty" json:",omitempty"`
	SecretOwners map[string]string `yaml:"secret_owners,omitempty" json:",omitempty"`
}

// ComposeSecretMount declares that Service should get SecretName mounted as a
// file at Target (default "/run/secrets/<SecretName>" when empty) inside a
// compose stack. Resolved into a ResolvedSecretFile at placement time.
type ComposeSecretMount struct {
	Service    string `yaml:"service"`
	SecretName string `yaml:"secret_name"`
	Target     string `yaml:"target,omitempty"`
	Mode       uint32 `yaml:"mode,omitempty"` // file perm bits; default 0400
}

// ComposeConfigMount declares that a cluster config value should be mounted
// as a file at Target inside a compose service.
type ComposeConfigMount struct {
	Service    string `yaml:"service"`
	ConfigName string `yaml:"config_name"`
	Target     string `yaml:"target,omitempty"`
	Mode       uint32 `yaml:"mode,omitempty"`
}

type PortMapping struct {
	ContainerPort uint32 `yaml:"container_port"`
	Protocol      string `yaml:"protocol"` // "tcp" | "udp"
}

// VolumeType discriminates what VolumeMount.Source refers to. The zero value
// ("") is treated as VolumeTypeBind for backward compatibility with specs
// that predate this field.
type VolumeType string

const (
	VolumeTypeBind   VolumeType = "bind"   // Source is a host path (or named-volume name), same as historical behavior
	VolumeTypeVolume VolumeType = "volume" // Source is an explicit named nerdctl volume
	VolumeTypeSecret VolumeType = "secret" // Source is a secret name, resolved from OpenBao at placement time
	VolumeTypeConfig VolumeType = "config" // Source is a config name, resolved from Raft at placement time
)

type VolumeMount struct {
	Type     VolumeType `yaml:"type,omitempty"`
	Source   string     `yaml:"source"` // host path / volume name, or secret name when Type == VolumeTypeSecret
	Target   string     `yaml:"target"` // defaults to "/run/secrets/<Source>" when Type == VolumeTypeSecret and empty
	ReadOnly bool       `yaml:"read_only,omitempty"`
	Mode     uint32     `yaml:"mode,omitempty"` // file perm bits, meaningful for secret/config; default 0400
}

// EffectiveType returns v.Type, treating the zero value as VolumeTypeBind so
// specs written before this field existed keep their original behavior.
func (v VolumeMount) EffectiveType() VolumeType {
	if v.Type == "" {
		return VolumeTypeBind
	}
	return v.Type
}

// SecretTarget returns v.Target, defaulting to "/run/secrets/<Source>" (the
// Docker Swarm convention) when unset. Only meaningful when
// v.EffectiveType() == VolumeTypeSecret.
func (v VolumeMount) SecretTarget() string {
	if v.Target != "" {
		return v.Target
	}
	return "/run/secrets/" + v.Source
}

// ResolvedSecretFile carries one secret's plaintext, resolved from OpenBao at
// placement time, from the leader to the target node over the placement RPC.
// It lives only on Workload (never on ContainerSpec/ComposeStackSpec, which
// are Raft-persisted) so plaintext never enters the durable log.
type ResolvedSecretFile struct {
	Name      string // secret name (== VolumeMount.Source / ComposeSecretMount.SecretName)
	Target    string // in-container path
	Mode      uint32
	Service   string // compose service name; empty for single containers
	Plaintext string
	IsConfig  bool
}

// PortAllocation records the host port auto-assigned for one container port.
type PortAllocation struct {
	ContainerPort uint32
	AllocatedPort uint32 // bound on the node's dataIP; auto-assigned by the leader
	Protocol      string // "tcp" | "udp"
}

type Workload struct {
	ID              string
	Kind            WorkloadKind
	Container       *ContainerSpec    // non-nil when Kind == KindContainer
	Stack           *ComposeStackSpec // non-nil when Kind == KindStack
	Phase           WorkloadPhase
	NodeID          string // empty = unscheduled
	CreatedAt       time.Time
	ScheduledAt     time.Time        // when the workload last entered PhaseScheduled
	PlacedAt        time.Time        // last successful placement; actual-state reports older than this are ignored
	PortAllocations []PortAllocation // auto-assigned host ports (containers only)
	GroupName       string           // non-empty on replica instances; equals the parent workload name
	// Rollout counts redeploys of a replicated parent. Replicas carry their
	// parent's, so a redeploy replaces them even when the spec is unchanged,
	// picking up new secret and config values.
	Rollout uint64
	// Revision is the Raft log index of the last checked write, 0 if there has
	// been none. A writer that read an older revision is refused.
	Revision uint64
	// KeepVolumes is set when removal was asked for with the volumes kept. It is
	// stored on the record, not only sent with the request, because a teardown
	// that fails is retried from this record, long after the request.
	KeepVolumes bool `json:",omitempty"`

	// ResolvedSecretFiles carries plaintext for Type==secret VolumeMount/
	// ComposeSecretMount entries, populated at placement time. Present only
	// on the leader→agent placement RPC payload; never Raft-persisted.
	ResolvedSecretFiles []ResolvedSecretFile

	// RegistryLogins are the pull logins for this workload's images, set at
	// placement only; never Raft-persisted, never logged.
	RegistryLogins []RegistryLogin `json:"-"`

	// SpecHash is SpecHash(w) of the committed workload, set by the leader
	// on the placement payload only; never Raft-persisted.
	SpecHash string `json:"-"`

	// SecretFetch holds one-time logins for declared secrets, set on the
	// placement payload only.
	SecretFetch *SecretFetch `json:"-"`
}

// ReplicaCount is the desired number of instances: Replicas when above one,
// otherwise 1.
func (w Workload) ReplicaCount() int {
	if w.Container != nil && w.Container.Replicas > 1 {
		return w.Container.Replicas
	}
	if w.Stack != nil && w.Stack.Replicas > 1 {
		return w.Stack.Replicas
	}
	return 1
}

// ReplicaChildID is the stable workload ID of replica index of a replica
// group whose parent workload has parentID.
func ReplicaChildID(parentID string, index int) string {
	return fmt.Sprintf("%s-r%d", parentID, index)
}

// Name returns the stable workload name from its spec.
func (w Workload) Name() string {
	if w.Container != nil {
		return w.Container.Name
	}
	if w.Stack != nil {
		return w.Stack.Name
	}
	return ""
}

type NodeStatus int32

const (
	NodeStatusUnspecified NodeStatus = iota
	NodeHealthy
	NodeDraining
	NodeUnreachable
)

type NodeResources struct {
	CPUCores    uint32
	MemoryBytes uint64
	DiskBytes   uint64
}

// ProtocolVersion is what this build understands of cluster state. Raise it
// when adding a Raft command or a persisted field that an older node would
// silently drop, and check Peer.RequireProtocol before writing it.
const ProtocolVersion uint32 = 12

// RevokedNode records a node removed from the cluster.
type RevokedNode struct {
	NodeID    string
	RemovedAt time.Time
}

type Node struct {
	ID         string
	Address    string // host:port for gRPC
	Status     NodeStatus
	Resources  NodeResources
	LastSeenAt time.Time
	TLSCert    []byte // DER-encoded self-signed cert for mTLS key pinning
	DataIP     string // routable IP for container traffic (ingress backend)
	// ProtocolVersion is the node's self-reported version; 0 means a build
	// from before nodes reported one.
	ProtocolVersion uint32

	// Mesh overlay fields. The node publishes its own MeshPubKey/MeshEndpoint
	// (its WireGuard public key and reachable UDP endpoint); the leader assigns
	// MeshSubnet/MeshAddr from the cluster mesh CIDR and keeps them stable across
	// re-registration. The private key never leaves the node and is never stored
	// here. See docs/mesh-network.md.
	MeshPubKey   string // WireGuard public key (base64)
	MeshEndpoint string // host:port for WireGuard (UDP, port >= 1024)
	MeshSubnet   string // leader-assigned /24 for this node's containers, e.g. "100.64.3.0/24"
	MeshAddr     string // this node's own address on the mesh (first host of MeshSubnet)
}

// IngressRule is an HTTP/HTTPS routing rule. ContainerFQDN identifies the target
// container (e.g. "ecouniversal" or "backend.myapp") and ContainerPort is the
// port it listens on. SystemPort is auto-assigned from the ingress pool (43000–45767)
// and used by proxyd and ingressd to route traffic — no TCP Service required.
type IngressRule struct {
	ID                     string
	Name                   string // optional short DNS label, e.g. "api" — resolves at <name>.svc.local; shares the svc.local namespace with Service.Name
	DomainID               string // required; host is derived from the linked Domain
	Host                   string // matched against Host header; empty = match all
	PathPrefix             string // matched against URL path prefix; empty = "/"
	StripPrefix            bool   // strip PathPrefix before forwarding to the backend
	ContainerFQDN          string // target container: "workload" or "service.workload"
	ContainerPort          uint32 // port the container listens on
	ResponseTimeoutSeconds uint32 // backend response inactivity timeout; 0 uses the 30s default
	SystemPort             uint32 // auto-assigned from ingress port pool (43000–45767)
	CreatedAt              time.Time
}

// Service is a named TCP endpoint. ContainerFQDN identifies the target container
// (e.g. "ecouniversal" or "backend.myapp") and ContainerPort is the port it listens
// on. SystemPort is auto-assigned from the service pool (40000–42767); proxyd
// listens on nodeDataIP:SystemPort and forwards to the container.
type Service struct {
	ID            string
	Name          string // short DNS label, e.g. "api"
	ContainerFQDN string // target container: "workload" or "service.workload"
	ContainerPort uint32 // port the container listens on
	SystemPort    uint32 // auto-assigned host port
	CreatedAt     time.Time
}

// HeadlessSelection chooses which instances of a headless service's target
// workload its alias resolves to.
type HeadlessSelection string

const (
	HeadlessGroup   HeadlessSelection = "group"   // every eligible instance of the workload (or replica group)
	HeadlessReplica HeadlessSelection = "replica" // exactly one logical instance
)

// HeadlessTarget is a logical reference to the endpoints a headless service
// resolves to. It binds to the top-level workload (the replica group's
// parent for replicated workloads) by kind and name, so it survives
// re-placement and a remove-and-redeploy, which is how workloads are
// updated. Names are unique per kind, so at most one workload matches.
type HeadlessTarget struct {
	WorkloadKind WorkloadKind
	WorkloadName string
	// WorkloadID is the legacy binding of aliases saved before name
	// binding; used only when WorkloadName is empty, and converted to a
	// name by the leader while that workload still exists.
	WorkloadID     string `json:",omitempty"`
	Selection      HeadlessSelection
	ReplicaIndex   int    // Selection == replica on a replicated workload: the replica (child) index
	ComposeService string // stacks only: the one Compose service the alias covers
	Ordinal        int    // stacks, Selection == replica: com.docker.compose.container-number (1-based)
}

// HeadlessService is a persistent internal DNS alias, <Name>.mesh, for
// selected mesh endpoints. It allocates no port, virtual IP or route: clients
// connect to the endpoint mesh IPs on ContainerPort directly (TCP or UDP).
type HeadlessService struct {
	ID            string
	Name          string // single DNS label, unique case-insensitively across mesh names
	ContainerPort uint32 // endpoint metadata only; no listener or translation
	Target        HeadlessTarget
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Domain is a named TLS-enabled virtual host. The ingress uses the stored
// certificate to terminate HTTPS connections whose SNI matches Name.
type Domain struct {
	ID                string
	Name              string // unique hostname, e.g. "api.example.com"
	TLSCert           string // PEM-encoded certificate
	TLSKey            string // PEM-encoded private key
	CSR               string // PEM-encoded certificate signing request; empty on old records
	CertificateSource string // "" or "manual" for uploaded certs, "openbao" or "acme" for managed certs
	PKIMount          string // OpenBao PKI engine mount, e.g. "pki"
	PKIRole           string // OpenBao PKI signing role
	CertTTLSeconds    uint32 // requested leaf validity; 0 uses the 30-day default
	Enabled           bool   // when false the ingress ignores this domain's cert
	CreatedAt         time.Time

	// ACME (Let's Encrypt, HTTP-01) — used when CertificateSource is "acme".
	ACMEEmail       string    // account contact
	ACMEDirectory   string    // ACME directory URL
	ACMEAccountKey  string    // PEM account key, kept in Raft like TLSKey
	ACMEToken       string    // pending HTTP-01 challenge token; ingressd answers for it
	ACMEKeyAuth     string    // key authorization served for ACMEToken
	ACMELastError   string    // why the last attempt failed; empty after success
	ACMELastAttempt time.Time // start of the last attempt
	ACMERetryAfter  time.Time // no new attempt before this time (backoff after failure)
	ACMEFailures    uint32    // consecutive failed attempts
	ACMEForceRenew  bool      // issue now even if the current certificate is not due
}

// API token roles.
const (
	TokenRoleAdmin    = "admin"
	TokenRoleReadOnly = "readonly"
)

// APIToken is a named, revocable bearer token for ctl and automation. The
// secret is shown once at creation; only its hash is stored. Revoking a token
// removes it.
type APIToken struct {
	ID        string
	Name      string
	Role      string // TokenRoleAdmin or TokenRoleReadOnly
	Owner     string // who created it, for display
	OwnerID   string // creating user's ID; "" when created by the bootstrap admin or the shared admin token
	Hash      string // hex SHA-256 of the secret part
	CreatedAt time.Time
	ExpiresAt time.Time // zero = never expires
}

// Registry is a configured Docker Registry v2 endpoint.
type Registry struct {
	ID       string
	Name     string // display name, e.g. "internal-harbor"
	URL      string // "https://registry.example.com" (no trailing slash)
	Username string // empty for unauthenticated registries
	Password string // legacy and fallback: stored in Raft when OpenBao is not configured
	// PasswordPath is where the password is kept in OpenBao. When set, Password is empty.
	PasswordPath string `json:",omitempty"`
	CreatedAt    time.Time
}

// RegistryPasswordPrefix is the OpenBao path of a registry's password: this
// prefix plus the registry ID. The extra segment cannot collide with a secret,
// whose name is a single segment under SecretPathPrefix.
const RegistryPasswordPrefix = SecretPathPrefix + "registry/"

// RegistryLogin is a username and password for one registry host, sent with a
// placement so only the node that pulls receives it.
type RegistryLogin struct {
	Host     string
	Username string
	Password string
}

// SecretPathPrefix is prepended to every secret's name to form its BaoPath.
const SecretPathPrefix = "orchestrator/"

// Secret is a named secret stored in the cluster's OpenBao instance.
// BaoPath is the KV v2 path within the configured mount (e.g. "orchestrator/db-pass").
// The plaintext value is fetched from OpenBao at placement time and injected as an env var.
type Secret struct {
	ID        string
	Name      string // unique cluster-wide label
	BaoPath   string // KV v2 path within OpenBaoConfig.Mount
	CreatedAt time.Time
}

// ConfigValue is a named, plaintext, cluster-wide config value stored directly
// in Raft state (no OpenBao involved). Unlike Secret, the value itself lives
// on the struct — config values are never sensitive and are resolved into env
// vars at placement time same as SecretRefs, but with no external round trip.
type ConfigValue struct {
	ID        string
	Name      string // unique cluster-wide label
	Value     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DeliveryTag is a per-cron-job choice of what happens when a firing's
// outcome is ambiguous (e.g. the node it was claimed on went unreachable
// mid-execution): AtLeastOnce retries, AtMostOnce accepts a missed run
// rather than risk a duplicate.
type DeliveryTag int32

const (
	DeliveryUnspecified DeliveryTag = iota
	AtLeastOnce
	AtMostOnce
)

func (d DeliveryTag) String() string {
	switch d {
	case AtLeastOnce:
		return "at-least-once"
	case AtMostOnce:
		return "at-most-once"
	default:
		return "unspecified"
	}
}

// FiringStatus is the lifecycle state of one CronFiring.
type FiringStatus int32

const (
	FiringStatusUnspecified FiringStatus = iota
	FiringClaimed
	FiringRunning
	FiringSucceeded
	FiringFailed
	FiringLost
)

func (s FiringStatus) String() string {
	switch s {
	case FiringClaimed:
		return "claimed"
	case FiringRunning:
		return "running"
	case FiringSucceeded:
		return "succeeded"
	case FiringFailed:
		return "failed"
	case FiringLost:
		return "lost"
	default:
		return "unknown"
	}
}

// CronJobSpec is a scheduled, image-based one-shot job definition — Raft
// desired state, replicated the same way as ContainerSpec/ComposeStackSpec.
type CronJobSpec struct {
	ID               string
	Name             string // unique cluster-wide label
	Schedule         string // standard 5-field cron expression, parsed with cron.ParseStandard
	Image            string
	Command          []string
	Env              []string // KEY=VALUE, same convention as ContainerSpec.Env
	Networks         []string // extra nerdctl networks to attach, in addition to the default bridge
	InsecureRegistry bool
	Timeout          time.Duration // hard execution timeout; must be >0
	DeliveryTag      DeliveryTag
	Paused           bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CronFiring is one attempt to run a CronJobSpec at a specific scheduled
// time. Stored in a flat map keyed by ID (ClusterState.CronFirings), not
// nested inside CronJobSpec — a job's history is a linear scan filtering by
// JobID, same idiom used elsewhere for cross-referencing flat maps.
//
// (JobID, ScheduledAt) is the logical uniqueness key enforced by the FSM: a
// new claim for the same key is rejected only while an existing firing for
// it is Claimed, Running, or Succeeded. A prior Lost or Failed firing does
// not block a new claim — that is how at-least-once retry works, without a
// separate "attempt number" being part of the uniqueness key itself.
type CronFiring struct {
	ID          string
	JobID       string
	NodeID      string
	ScheduledAt time.Time
	Status      FiringStatus
	Attempt     int // display-only; computed by the FSM at claim time
	ClaimedAt   time.Time
	StartedAt   time.Time // zero until Running
	FinishedAt  time.Time // zero until terminal
	ExitCode    int32     // valid once Status is Succeeded or Failed
	DurationMS  int64
	OutputTail  string // bounded combined stdout+stderr tail
	Error       string // dial/RPC/agent-rejection reason; empty when the exit code is the whole story
}

// OpenBaoConfig holds the connection parameters for the cluster's OpenBao instance.
// All nodes read this from Raft state to resolve secrets at placement time.
//
// Two auth methods are supported: static token (legacy/default, when RoleID
// is empty) and AppRole (when RoleID is set — Token is ignored in that case).
// AppRole credentials are replicated via Raft exactly like Token was before,
// so this doesn't change the cluster's existing trust boundary (every Raft
// member already saw the plaintext OpenBao credential); it only swaps a
// long-lived static token for a short-lived, renewable login.
type OpenBaoConfig struct {
	Address            string // e.g. "https://bao.example.com:8200"
	Token              string // service token scoped to KV read/write on <mount>/data/orchestrator/*; used when RoleID is empty
	RoleID             string // AppRole role_id; when set, AppRole login is used instead of Token
	SecretID           string // AppRole secret_id
	AuthMount          string // AppRole auth backend mount path; defaults to "approle" when empty
	Mount              string // KV v2 mount path; defaults to "secret" when empty
	InsecureSkipVerify bool   // skip TLS certificate verification entirely (testing only)
}

// TrustedCA is a cluster-wide CA certificate that can be used to verify TLS
// connections to internally-signed services. Each entry holds exactly one CA
// certificate (add multiple entries for multiple CAs) and is scoped by the
// two Applies flags to one or both consumers: the OpenBao connection and/or
// container/compose registry image pulls.
type TrustedCA struct {
	ID                  string
	Label               string // display name, e.g. "Internal Corp CA"
	PEM                 string // a single CA certificate in PEM format
	AppliesToOpenBao    bool   // trust this CA when verifying the OpenBao connection
	AppliesToRegistries bool   // trust this CA when verifying container/compose image registries
	CreatedAt           time.Time
}

// ParseCert decodes the CA's PEM block and parses it as an X.509 certificate.
func (ca TrustedCA) ParseCert() (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(ca.PEM))
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	return x509.ParseCertificate(block.Bytes)
}

// Expired reports whether the CA certificate is outside its validity window,
// or can't be parsed at all (treated as untrusted rather than silently used).
func (ca TrustedCA) Expired() bool {
	cert, err := ca.ParseCert()
	if err != nil {
		return true
	}
	now := time.Now()
	return now.Before(cert.NotBefore) || now.After(cert.NotAfter)
}

// OpenBaoTrustBundle concatenates the PEM of every non-expired CA flagged
// AppliesToOpenBao, for use as the RootCAs pool verifying the OpenBao
// connection.
func OpenBaoTrustBundle(cas map[string]TrustedCA) string {
	return trustBundle(cas, func(c TrustedCA) bool { return c.AppliesToOpenBao })
}

// RegistryTrustBundle concatenates the PEM of every non-expired CA flagged
// AppliesToRegistries, for use when verifying container/compose image
// registries.
func RegistryTrustBundle(cas map[string]TrustedCA) string {
	return trustBundle(cas, func(c TrustedCA) bool { return c.AppliesToRegistries })
}

func trustBundle(cas map[string]TrustedCA, match func(TrustedCA) bool) string {
	var sb strings.Builder
	for _, c := range cas {
		if !match(c) || c.Expired() {
			continue
		}
		sb.WriteString(c.PEM)
		sb.WriteString("\n")
	}
	return sb.String()
}

// WorkloadTemplate is a saved workload definition that can be redeployed.
type WorkloadTemplate struct {
	ID          string
	Name        string
	Description string
	Kind        WorkloadKind
	Container   *ContainerSpec
	Stack       *ComposeStackSpec
	CreatedAt   time.Time
}

// User is an AD-backed web-console account. Authentication is delegated to LDAP;
// the user store is an allowlist of AD usernames that are permitted to log in.
type User struct {
	ID         string
	Username   string // AD username used for LDAP bind
	Enabled    bool
	CreatedAt  time.Time
	MFASecret  string // base32 TOTP secret; empty = not enrolled
	MFAEnabled bool   // true after user completes first-time TOTP setup
}

type ActualContainer struct {
	WorkloadID  string
	ContainerID string
	Name        string
	Status      string    // nerdctl status string (e.g. "Up 5 minutes", "Exited (1)")
	StartedAt   time.Time // zero if not running
	MeshIP      string    // container's IP on mesh0; empty if not on mesh or not yet assigned

	// Compose identity from the standard com.docker.compose.* labels of the
	// inspected container. Empty/0 for standalone containers. A Compose
	// container carries its stack's WorkloadID but is never a standalone
	// placement: consumers must check ComposeProject before treating it as one.
	ComposeProject string
	ComposeService string
	ComposeNumber  int // 1-based container-number within the service

	// State is the normalized runtime state: "running", "exited", "created",
	// "restarting", "paused", or "" when unknown (including reports from
	// nodes that predate the field). ExitCode is meaningful when "exited".
	State    string
	ExitCode int

	// Release and HealthPath come from the labels of an app's container.
	// Health is what probing the path found (Healthy, Unhealthy or "").
	Release      string
	HealthPath   string
	Health       string
	HealthDetail string

	// MTLS is set on an application container that has a workload proxy.
	MTLS *ReplicaMTLS
	// Replace asks the leader to place this replica again, which is how its
	// networks change when it moves behind or out from behind a proxy.
	Replace bool
}

// Container runtime states reported in ActualContainer.State.
const (
	StateRunning = "running"
	StateExited  = "exited"
)

type ActualStack struct {
	WorkloadID string
	Name       string
	Services   []ActualContainer
}

// NodeMetrics holds point-in-time resource utilization for a node.
type NodeMetrics struct {
	MemTotalBytes  uint64
	MemUsedBytes   uint64
	DiskTotalBytes uint64
	DiskUsedBytes  uint64
}

// ContainerStats holds runtime resource usage for one container.
type ContainerStats struct {
	WorkloadID    string
	ContainerID   string
	Name          string
	CPUPercent    float64
	MemUsedBytes  uint64
	MemLimitBytes uint64
}

type ActualWorkloadState struct {
	NodeID         string
	Containers     []ActualContainer
	Stacks         []ActualStack
	Metrics        NodeMetrics
	ContainerStats []ContainerStats
	ReportedAt     time.Time
	Problems       []string // faults on the node that need attention
}
