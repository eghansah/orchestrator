package types

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Workload-to-workload mTLS. See docs/workload-mtls.md.

// MTLSMode is the cluster-wide rollout stage.
type MTLSMode string

const (
	// MTLSOff runs no proxies. It is what a cluster that has never set a mode
	// means, so upgrading changes nothing until an administrator migrates.
	MTLSOff MTLSMode = "off"
	// MTLSPermissive runs proxies and callers use TLS between them, but
	// inbound plaintext is still accepted. Nothing is enforced.
	MTLSPermissive MTLSMode = "permissive"
	// MTLSStrict rejects inbound plaintext to every service not opted out.
	MTLSStrict MTLSMode = "strict"
)

// Default allowed-callers policy, for services without their own list.
const (
	MTLSCallersAny  = "any"  // any workload with a certificate from this cluster
	MTLSCallersNone = "none" // nobody until listed
)

// Identities that are not workloads. ':' is not legal in a workload name.
const (
	IdentityIngress = "system:ingress"
	IdentityHealth  = "system:health" // the node agent's health probes
)

// WorkloadCA signs workload certificates. KeyPEM must never leave cluster
// state and the signing leader.
type WorkloadCA struct {
	ID        string    `json:"id"`
	CertPEM   string    `json:"cert_pem"`
	KeyPEM    string    `json:"key_pem"`
	CreatedAt time.Time `json:"created_at"`
	// Signing marks the one CA new certificates are issued from. Every CA in
	// the list is trusted, so rotation is add, activate, then retire.
	Signing bool `json:"signing"`
}

// MTLSSettings are the cluster-wide controls.
type MTLSSettings struct {
	Mode           MTLSMode      `json:"mode"`
	ProhibitOptOut bool          `json:"prohibit_opt_out"`
	DefaultCallers string        `json:"default_callers"`
	CertTTL        time.Duration `json:"cert_ttl"`
	RenewBefore    time.Duration `json:"renew_before"`
	CAs            []WorkloadCA  `json:"cas,omitempty"`
}

const (
	DefaultCertTTL     = 24 * time.Hour
	DefaultRenewBefore = 8 * time.Hour
	MinCertTTL         = 10 * time.Minute
	MaxCertTTL         = 30 * 24 * time.Hour
)

// Normalized fills unset fields with their defaults.
func (s MTLSSettings) Normalized() MTLSSettings {
	if s.Mode == "" {
		s.Mode = MTLSOff
	}
	if s.DefaultCallers == "" {
		s.DefaultCallers = MTLSCallersAny
	}
	if s.CertTTL == 0 {
		s.CertTTL = DefaultCertTTL
	}
	if s.RenewBefore == 0 {
		s.RenewBefore = min(DefaultRenewBefore, s.CertTTL/3)
	}
	return s
}

// Validate checks a normalized value.
func (s MTLSSettings) Validate() error {
	switch s.Mode {
	case MTLSOff, MTLSPermissive, MTLSStrict:
	default:
		return fmt.Errorf("unknown mTLS mode %q; valid: off|permissive|strict", s.Mode)
	}
	if s.DefaultCallers != MTLSCallersAny && s.DefaultCallers != MTLSCallersNone {
		return fmt.Errorf("unknown default callers %q; valid: any|none", s.DefaultCallers)
	}
	if s.CertTTL < MinCertTTL || s.CertTTL > MaxCertTTL {
		return fmt.Errorf("certificate lifetime must be between %s and %s", MinCertTTL, MaxCertTTL)
	}
	if s.RenewBefore <= 0 || s.RenewBefore >= s.CertTTL {
		return fmt.Errorf("renew-before must be positive and shorter than the certificate lifetime")
	}
	return nil
}

// SigningCA returns the CA to issue from.
func (s MTLSSettings) SigningCA() (WorkloadCA, bool) {
	i := slices.IndexFunc(s.CAs, func(c WorkloadCA) bool { return c.Signing })
	if i < 0 {
		return WorkloadCA{}, false
	}
	return s.CAs[i], true
}

// TrustBundle is every trusted CA certificate, concatenated.
func (s MTLSSettings) TrustBundle() string {
	var b strings.Builder
	for _, c := range s.CAs {
		b.WriteString(c.CertPEM)
	}
	return b.String()
}

// MTLSPolicy is one service's exceptions and restrictions, keyed by identity
// (the workload name, shared by its replicas) so it survives redeploys.
type MTLSPolicy struct {
	Service string `json:"service"`
	// InboundOptOut accepts plaintext. The service still calls others with its
	// identity. Ignored while the cluster prohibits opt-outs.
	InboundOptOut bool `json:"inbound_opt_out"`
	// RestrictCallers limits callers to AllowedCallers (which may be empty);
	// otherwise the cluster default applies.
	RestrictCallers bool     `json:"restrict_callers"`
	AllowedCallers  []string `json:"allowed_callers,omitempty"`
	// ProxyProtocol sends PROXY v2 to the application, which must support it.
	ProxyProtocol bool      `json:"proxy_protocol,omitempty"`
	UpdatedBy     string    `json:"updated_by"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// MTLSAuditEntry records one policy or settings change.
type MTLSAuditEntry struct {
	At      time.Time `json:"at"`
	Actor   string    `json:"actor"`
	Service string    `json:"service,omitempty"` // "" for a cluster setting
	Detail  string    `json:"detail"`
}

// ReplicaMTLS is what a node observed about one replica's proxy.
type ReplicaMTLS struct {
	ProxyRunning bool `json:"proxy_running"`
	// Isolated is true when the application's only network is its private one
	// and it publishes no ports.
	Isolated bool `json:"isolated"`
	// RequiresTLS is true when the running proxy rejects inbound plaintext.
	RequiresTLS bool `json:"requires_tls"`
	// Applied is the config generation the proxy runs; Wanted the newest one.
	Applied      string    `json:"applied,omitempty"`
	Wanted       string    `json:"wanted,omitempty"`
	CertSerial   string    `json:"cert_serial,omitempty"`
	CertNotAfter time.Time `json:"cert_not_after"`
	RenewalError string    `json:"renewal_error,omitempty"`
	Error        string    `json:"error,omitempty"`
	// ProxyIP is the proxy's address on the node's default bridge.
	ProxyIP string `json:"proxy_ip,omitempty"`
}
