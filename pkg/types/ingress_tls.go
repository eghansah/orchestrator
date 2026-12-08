package types

import (
	"fmt"
	"strings"
)

const DefaultTLS12Ciphers = "ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305"
const DefaultTLS13Ciphers = "TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256:TLS_AES_128_GCM_SHA256"

// IngressTLSPolicy controls the cluster-wide HTTPS listener in ingressd.
// Cipher lists can be narrowed or reordered, but only forward-secret AEAD
// suites are accepted so an admin UI edit cannot re-enable weak suites.
type IngressTLSPolicy struct {
	MinVersion   string `json:"min_version" yaml:"min_version"`
	TLS12Ciphers string `json:"tls12_ciphers" yaml:"tls12_ciphers"`
	TLS13Ciphers string `json:"tls13_ciphers" yaml:"tls13_ciphers"`
	StrictSNI    bool   `json:"strict_sni" yaml:"strict_sni"`
	RedirectHTTP bool   `json:"redirect_http" yaml:"redirect_http"`
	HSTSMaxAge   uint32 `json:"hsts_max_age" yaml:"hsts_max_age"`
}

func DefaultIngressTLSPolicy() IngressTLSPolicy {
	return IngressTLSPolicy{
		MinVersion: "TLSv1.2", TLS12Ciphers: DefaultTLS12Ciphers,
		TLS13Ciphers: DefaultTLS13Ciphers, StrictSNI: true,
		RedirectHTTP: true, HSTSMaxAge: 31536000,
	}
}

func (p IngressTLSPolicy) Validate() error {
	if p.MinVersion != "TLSv1.2" && p.MinVersion != "TLSv1.3" {
		return fmt.Errorf("minimum TLS version must be TLSv1.2 or TLSv1.3")
	}
	if err := validateCipherList(p.TLS12Ciphers, DefaultTLS12Ciphers); err != nil {
		return fmt.Errorf("TLS 1.2 ciphers: %w", err)
	}
	if err := validateCipherList(p.TLS13Ciphers, DefaultTLS13Ciphers); err != nil {
		return fmt.Errorf("TLS 1.3 ciphers: %w", err)
	}
	if p.HSTSMaxAge > 63072000 {
		return fmt.Errorf("HSTS max-age must be at most 63072000 seconds")
	}
	return nil
}

func validateCipherList(list, allowed string) error {
	valid := make(map[string]bool)
	for _, cipher := range strings.Split(allowed, ":") {
		valid[cipher] = true
	}
	seen := make(map[string]bool)
	for _, cipher := range strings.Split(list, ":") {
		if !valid[cipher] {
			return fmt.Errorf("unsupported cipher %q", cipher)
		}
		if seen[cipher] {
			return fmt.Errorf("duplicate cipher %q", cipher)
		}
		seen[cipher] = true
	}
	return nil
}
