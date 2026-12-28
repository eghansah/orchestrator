package wlmtls

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Files the node agent and a proxy share. The config directory is mounted
// read-only into the proxy and not at all into the application.
const (
	ConfigFile = "config.json"
	CertFile   = "workload.pem" // certificate and key
	CAFile     = "ca.pem"
	StatusFile = "status.json"

	ConfigDir = "/etc/mtls"
	StatusDir = "/run/mtls"
)

// DrainTimeout bounds how long a connection opened before a certificate
// rotation may outlive it.
const DrainTimeout = time.Hour

// Server is one real backend address.
type Server struct {
	Address string `json:"address"` // ip:port
	// TLSName is the identity to require of the server; "" dials plaintext,
	// which is only ever set for a destination that has no proxy.
	TLSName string `json:"tls_name,omitempty"`
}

// Outbound is one destination the application may call, on a virtual IP.
type Outbound struct {
	Name    string   `json:"name"` // DNS name, for logs
	VIP     string   `json:"vip"`
	Port    uint32   `json:"port"`
	Servers []Server `json:"servers,omitempty"`
}

// Inbound is how callers reach the application.
type Inbound struct {
	Ports []uint32 `json:"ports,omitempty"`
	// RequireTLS rejects plaintext and enforces the caller list. Without it
	// both are accepted and a disallowed caller is only logged.
	RequireTLS    bool     `json:"require_tls"`
	Callers       []string `json:"callers,omitempty"` // may include AnyWorkload
	ProxyProtocol bool     `json:"proxy_protocol,omitempty"`
}

// SidecarConfig is everything one proxy does.
type SidecarConfig struct {
	Identity  string          `json:"identity"`
	Replica   string          `json:"replica"`
	AppIP     string          `json:"app_ip"`
	PrivateIP string          `json:"private_ip"` // the proxy's address on the private network
	VIPPrefix string          `json:"vip_prefix"` // private subnet; its addresses are never inbound ones
	Inbound   Inbound         `json:"inbound"`
	Outbound  []Outbound      `json:"outbound,omitempty"`
	DNS       proxycfg.Config `json:"dns"`
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

// SecurityEpoch changes when what is admitted inbound changes. A proxy then
// restarts instead of reloading, which closes the connections admitted under
// the old policy.
func (c SidecarConfig) SecurityEpoch() string { return digest(c.Inbound) }

func safeName(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r == '.' || r == '-' || r == '_' || r == '+' || r == ':' || r == '*' ||
			r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
}

// Validate refuses anything that could change the meaning of the HAProxy
// configuration it is written into.
func (c SidecarConfig) Validate() error {
	for _, s := range append([]string{c.Identity, c.Replica}, c.Inbound.Callers...) {
		if !safeName(s) {
			return fmt.Errorf("unsafe name %q", s)
		}
	}
	for _, ip := range []string{c.AppIP, c.PrivateIP} {
		if _, err := netip.ParseAddr(ip); err != nil {
			return err
		}
	}
	for _, o := range c.Outbound {
		if _, err := netip.ParseAddr(o.VIP); err != nil {
			return err
		}
		if !safeName(o.Name) {
			return fmt.Errorf("unsafe destination name %q", o.Name)
		}
		for _, s := range o.Servers {
			if _, err := netip.ParseAddrPort(s.Address); err != nil {
				return err
			}
			if s.TLSName != "" && !safeName(s.TLSName) {
				return fmt.Errorf("unsafe server name %q", s.TLSName)
			}
		}
	}
	return nil
}

// proxyThreads is HAProxy's thread count.
const proxyThreads = 4

// RenderHAProxy writes the configuration for a proxy whose inbound addresses
// are external (every address it has except loopback and the private network).
func RenderHAProxy(c SidecarConfig, external []netip.Addr) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	crt, ca := ConfigDir+"/"+CertFile, ConfigDir+"/"+CAFile

	w("global")
	w("    master-worker")
	w("    log stdout format raw local0")
	w("    hard-stop-after %ds", int(DrainTimeout.Seconds()))
	// One proxy serves one replica. A thread per host core costs memory and,
	// with OpenSSL 3, spends new-connection time contending for locks.
	w("    nbthread %d", proxyThreads)
	w("    ssl-default-bind-options ssl-min-ver TLSv1.3")
	w("    ssl-default-server-options ssl-min-ver TLSv1.3")
	w("defaults")
	w("    mode tcp")
	w("    log global")
	w("    timeout connect 5s")
	w("    timeout client 1h")
	w("    timeout server 1h")
	w("    timeout client-fin 30s")
	w("    timeout client-hs 10s")
	w("    retries 3")
	w("    option redispatch 1")

	var binds []netip.Addr
	for _, a := range external {
		if a.String() != c.PrivateIP {
			binds = append(binds, a)
		}
	}
	slices.SortFunc(binds, netip.Addr.Compare)

	// authorize writes the caller check for a frontend that has verified a
	// client certificate, and the log line that records its outcome.
	authorize := func(enforce bool, port uint32) {
		var named []string
		for _, caller := range c.Inbound.Callers {
			if caller != AnyWorkload {
				named = append(named, caller)
			}
		}
		named = append(named, types.IdentityHealth)
		w("    acl listed ssl_c_s_dn(cn) -m str %s", strings.Join(named, " "))
		allowed := "listed"
		if slices.Contains(c.Inbound.Callers, AnyWorkload) {
			w("    acl system ssl_c_s_dn(cn) -m beg system:")
			w("    acl workload ssl_c_s_dn(cn) -m found")
			allowed = "listed || workload !system"
		}
		refuse := "would-deny"
		if enforce {
			refuse = "deny"
		}
		w("    tcp-request content set-var(sess.authz) str(allow) if %s", allowed)
		w("    tcp-request content set-var(sess.authz) str(%s) unless { var(sess.authz) -m found }", refuse)
		if enforce {
			w("    tcp-request content reject if { var(sess.authz) -m str deny }")
		}
		w(`    log-format "in identity=%s port=%d caller=%%{+Q}[ssl_c_s_dn(cn)] replica=%%{+Q}[ssl_c_s_dn(ou)] authz=%%[var(sess.authz)] tls=%%[ssl_fc] src=%%ci state=%%ts"`, c.Identity, port)
	}
	sendProxy := ""
	if c.Inbound.ProxyProtocol {
		sendProxy = " send-proxy-v2"
	}

	for _, port := range c.Inbound.Ports {
		if len(binds) == 0 {
			break
		}
		w("frontend in_%d", port)
		for _, a := range binds {
			if c.Inbound.RequireTLS {
				w("    bind %s:%d ssl crt %s ca-file %s verify required", a, port, crt, ca)
			} else {
				w("    bind %s:%d", a, port)
			}
		}
		if c.Inbound.RequireTLS {
			authorize(true, port)
			w("    default_backend app_%d", port)
		} else {
			// Another proxy announces itself by SNI; anything else, including
			// an application's own TLS, goes through untouched.
			// A server-first protocol waits this long on every plaintext
			// connection; a ClientHello arrives well inside it.
			w("    tcp-request inspect-delay 500ms")
			w("    tcp-request content accept if { req.ssl_sni -m end %s }", ServerNameSuffix)
			w("    tcp-request content accept if WAIT_END")
			w("    tcp-request content accept if !{ req.ssl_hello_type 1 } { req.len gt 0 }")
			w(`    log-format "in identity=%s port=%d caller=- authz=plaintext src=%%ci state=%%ts"`, c.Identity, port)
			w("    use_backend tls_%d if { req.ssl_sni -m end %s }", port, ServerNameSuffix)
			w("    default_backend app_%d", port)
			w("backend tls_%d", port)
			w("    server loop abns@in%d send-proxy-v2", port)
			w("frontend intls_%d", port)
			w("    bind abns@in%d accept-proxy ssl crt %s ca-file %s verify required", port, crt, ca)
			authorize(false, port)
			w("    default_backend app_%d", port)
		}
		w("backend app_%d", port)
		w("    server app %s:%d%s", c.AppIP, port, sendProxy)
	}

	out := slices.Clone(c.Outbound)
	slices.SortFunc(out, func(x, y Outbound) int {
		return cmp.Or(cmp.Compare(x.VIP, y.VIP), cmp.Compare(x.Port, y.Port))
	})
	for _, o := range out {
		id := strings.ReplaceAll(o.VIP, ".", "_") + fmt.Sprintf("_%d", o.Port)
		w("frontend out_%s", id)
		w("    bind %s:%d", o.VIP, o.Port)
		// Only this replica's application may use its identity.
		w("    tcp-request connection reject unless { src %s }", c.AppIP)
		w(`    log-format "out identity=%s destination=%s:%d server=%%s/%%si state=%%ts"`, c.Identity, o.Name, o.Port)
		w("    default_backend dst_%s", id)
		w("backend dst_%s", id)
		w("    balance roundrobin")
		for i, s := range o.Servers {
			if s.TLSName == "" {
				w("    server s%d %s", i, s.Address)
				continue
			}
			w("    server s%d %s ssl crt %s ca-file %s verify required verifyhost %s sni str(%s)", i, s.Address, crt, ca, s.TLSName, s.TLSName)
		}
	}
	return b.String(), nil
}
