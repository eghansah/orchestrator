package ingresscfg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/eghansah/orchestrator/internal/acmecert"
	"github.com/eghansah/orchestrator/internal/meshidx"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Backend describes one ingress route — the data ingressd needs to generate
// an HAProxy frontend ACL + backend stanza.
type Backend struct {
	ID                     string   `json:"id"`                                 // ingress rule ID; used to name HAProxy objects
	Host                   string   `json:"host"`                               // virtual host to match; empty = catch-all
	PathPrefix             string   `json:"path_prefix"`                        // URL path prefix; empty treated as "/"
	StripPrefix            bool     `json:"strip_prefix"`                       // strip path prefix before forwarding
	NodeDataIP             string   `json:"node_data_ip"`                       // data-plane IP of the node running the workload
	SystemPort             uint32   `json:"system_port"`                        // proxyd-bound well-known port on that node
	TLSCert                string   `json:"tls_cert"`                           // PEM cert chain; empty = HTTP-only backend
	TLSKey                 string   `json:"tls_key"`                            // PEM private key
	ContainerPort          uint32   `json:"container_port"`                     // port the container listens on; paired with MeshIPs
	ResponseTimeoutSeconds uint32   `json:"response_timeout_seconds,omitempty"` // 0 inherits HAProxy's 30s default
	MeshIPs                []string `json:"mesh_ips,omitempty"`
	Unavailable            bool     `json:"unavailable,omitempty"` // replica group has no live mesh endpoint
	// TLSName is set when the target is behind a workload mTLS proxy: ingressd
	// connects with its own workload certificate and accepts only this name.
	TLSName string `json:"tls_name,omitempty"`
}

// ACMEChallenge is a pending HTTP-01 challenge that ingressd answers directly,
// ahead of any redirect or route, for the given host.
type ACMEChallenge struct {
	Host    string `json:"host"`
	Token   string `json:"token"`
	KeyAuth string `json:"key_auth"`
}

// Config is the full contents of <dataDir>/ingress/config.json.
type Config struct {
	Backends       []Backend              `json:"backends"`
	TLSPolicy      types.IngressTLSPolicy `json:"tls_policy"`
	ACMEChallenges []ACMEChallenge        `json:"acme_challenges,omitempty"`
	// ClientCert fingerprints ingressd's workload certificate, so that a
	// renewal reloads HAProxy.
	ClientCert string `json:"client_cert,omitempty"`
}

// parseFQDN extracts the workload name from a container FQDN.
// "ecouniversal" → "ecouniversal"; "backend.myapp" → "myapp"
func parseFQDN(fqdn string) string {
	if i := strings.LastIndex(fqdn, "."); i >= 0 {
		return fqdn[i+1:]
	}
	return fqdn
}

// ClientCertFingerprint identifies ingressd's current workload certificate and
// trust bundle, "" without them.
func ClientCertFingerprint(dataDir string) string {
	h := sha256.New()
	for _, name := range []string{"client.pem", "ca.pem"} {
		data, err := os.ReadFile(filepath.Join(dataDir, "ingress", "mtls", name))
		if err != nil {
			return ""
		}
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Write atomically rewrites <dataDir>/ingress/config.json from current cluster state.
// Rules whose workload is unresolvable or unscheduled are omitted.
// Each IngressRule has its own SystemPort (allocated by the Raft FSM); no TCP Service required.
//
// meshEntries carries the current mesh IPs known for each workload/replica-group
// (nil at cold start, before mesh IP discovery has run a poll cycle — this is
// intentional and forces callers to fall back to NodeDataIP/SystemPort). Write
// itself doesn't decide the fallback; it just carries both the mesh IPs (if any)
// and the always-present NodeDataIP/SystemPort so the consumer (ingressd) can
// decide at render time.
func Write(dataDir string, state internraft.ClusterState, meshEntries []meshidx.MeshEntry) error {
	cfg := Config{TLSPolicy: types.DefaultIngressTLSPolicy(), ClientCert: ClientCertFingerprint(dataDir)}
	strict := wlmtls.Settings(state).Mode == types.MTLSStrict
	if state.IngressTLSPolicy != nil {
		cfg.TLSPolicy = *state.IngressTLSPolicy
	}

	// name (workload or replica-group) → mesh IPs, built once for this write.
	meshByName := make(map[string][]string, len(meshEntries))
	for _, me := range meshEntries {
		meshByName[me.Name] = me.MeshIPs
	}

	// Challenges do not depend on any ingress rule: the first certificate is
	// requested before the domain is routed anywhere.
	for _, d := range state.Domains {
		if d.CertificateSource != "acme" || !d.Enabled || d.ACMEToken == "" {
			continue
		}
		if !acmecert.ValidToken(d.ACMEToken, d.ACMEKeyAuth) || acmecert.ValidateName(d.Name) != nil {
			slog.Warn("ACME challenge left out of the proxy configuration", "domain", d.Name)
			continue
		}
		cfg.ACMEChallenges = append(cfg.ACMEChallenges, ACMEChallenge{Host: d.Name, Token: d.ACMEToken, KeyAuth: d.ACMEKeyAuth})
	}
	sort.Slice(cfg.ACMEChallenges, func(i, j int) bool { return cfg.ACMEChallenges[i].Host < cfg.ACMEChallenges[j].Host })

	for _, rule := range state.IngressRules {
		if rule.SystemPort == 0 {
			continue
		}
		host := rule.Host
		var tlsCert, tlsKey string

		if rule.DomainID != "" {
			d, ok := state.Domains[rule.DomainID]
			if !ok || !d.Enabled {
				continue
			}
			host = d.Name
			tlsCert = d.TLSCert
			tlsKey = d.TLSKey
		} else if host != "" {
			// CLI-created rules carry a hostname rather than a domain ID.
			// Attach the registered domain certificate when the names match.
			for _, d := range state.Domains {
				if d.Enabled && strings.EqualFold(d.Name, host) {
					host = d.Name
					tlsCert = d.TLSCert
					tlsKey = d.TLSKey
					break
				}
			}
		}

		// Rules stored before these were validated must not reach HAProxy.
		if err := errors.Join(types.ValidateIngressHost(host), types.ValidateIngressPath(rule.PathPrefix)); err != nil {
			slog.Warn("ingress rule left out of the proxy configuration", "rule", rule.ID, "err", err)
			continue
		}

		wl, ok := findWorkload(state, parseFQDN(rule.ContainerFQDN))
		if !ok {
			continue
		}
		meshIPs := meshByName[meshidx.GroupNameForWorkload(wl)]
		group := wl.GroupName == "" && wl.ReplicaCount() > 1
		var nodeDataIP string
		if !group {
			if wl.NodeID == "" {
				continue
			}
			node, found := state.Nodes[wl.NodeID]
			if !found {
				continue
			}
			nodeDataIP = node.DataIP
		}

		tlsName := ""
		if strict && wlmtls.Unsupported(wl) == "" {
			tlsName = wlmtls.ServerName(wlmtls.Identity(wl))
		}

		cfg.Backends = append(cfg.Backends, Backend{
			TLSName:                tlsName,
			ID:                     rule.ID,
			Host:                   host,
			PathPrefix:             rule.PathPrefix,
			StripPrefix:            rule.StripPrefix,
			NodeDataIP:             nodeDataIP,
			SystemPort:             rule.SystemPort,
			TLSCert:                tlsCert,
			TLSKey:                 tlsKey,
			ContainerPort:          rule.ContainerPort,
			ResponseTimeoutSeconds: rule.ResponseTimeoutSeconds,
			MeshIPs:                meshIPs,
			Unavailable:            group && len(meshIPs) == 0,
		})
	}

	dir := filepath.Join(dataDir, "ingress")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	dst := filepath.Join(dir, "config.json")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// ConfigPath returns the canonical path for the ingress config file.
func ConfigPath(dataDir string) string {
	return filepath.Join(dataDir, "ingress", "config.json")
}

func findWorkload(state internraft.ClusterState, name string) (types.Workload, bool) {
	for _, wl := range state.Workloads {
		if wl.Name() == name {
			return wl, true
		}
	}
	return types.Workload{}, false
}
