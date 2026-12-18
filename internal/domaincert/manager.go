package domaincert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/baoclient"
	"github.com/eghansah/orchestrator/pkg/types"
)

const DefaultTTLSeconds uint32 = 30 * 24 * 60 * 60

type Signer interface {
	SignCSR(context.Context, string, string, string, string, time.Duration) (baoclient.SignedCertificate, error)
}

func ValidateConfig(d types.Domain) error {
	if d.PKIMount == "" || d.PKIRole == "" {
		return fmt.Errorf("PKI mount and role are required")
	}
	if d.CertTTLSeconds != 0 && (d.CertTTLSeconds < 3600 || d.CertTTLSeconds > 90*24*3600) {
		return fmt.Errorf("certificate TTL must be between 1 hour and 90 days")
	}
	return nil
}

// Issue creates a fresh local key and signs its CSR with OpenBao. It only
// returns a replacement after the certificate and chain have been checked.
func Issue(ctx context.Context, signer Signer, domain types.Domain) (types.Domain, error) {
	if err := ValidateConfig(domain); err != nil {
		return domain, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return domain, fmt.Errorf("generate domain key: %w", err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: domain.Name}, DNSNames: []string{domain.Name},
	}, key)
	if err != nil {
		return domain, fmt.Errorf("generate domain CSR: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return domain, fmt.Errorf("encode domain key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	ttl := domain.CertTTLSeconds
	if ttl == 0 {
		ttl = DefaultTTLSeconds
	}
	signed, err := signer.SignCSR(ctx, domain.PKIMount, domain.PKIRole, string(csrPEM), domain.Name, time.Duration(ttl)*time.Second)
	if err != nil {
		return domain, fmt.Errorf("OpenBao sign %s: %w", domain.Name, err)
	}
	if len(signed.CAChain) == 0 {
		return domain, fmt.Errorf("OpenBao returned no CA chain")
	}
	chain := signed.Certificate
	if !strings.HasSuffix(chain, "\n") {
		chain += "\n"
	}
	for _, ca := range signed.CAChain {
		chain += strings.TrimSpace(ca) + "\n"
	}
	if err := ValidateIssued(domain.Name, chain, string(keyPEM)); err != nil {
		return domain, fmt.Errorf("OpenBao certificate: %w", err)
	}
	updated := domain
	updated.TLSCert = chain
	updated.TLSKey = string(keyPEM)
	updated.CSR = string(csrPEM)
	updated.CertificateSource = "openbao"
	return updated, nil
}

func ValidateIssued(name, chainPEM, keyPEM string) error {
	pair, err := tls.X509KeyPair([]byte(chainPEM), []byte(keyPEM))
	if err != nil {
		return fmt.Errorf("certificate and key: %w", err)
	}
	if len(pair.Certificate) < 2 {
		return fmt.Errorf("certificate chain is missing")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	if err := leaf.VerifyHostname(name); err != nil {
		return err
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) || leaf.IsCA {
		return fmt.Errorf("leaf certificate is expired, not yet valid, or a CA")
	}
	roots := x509.NewCertPool()
	intermediates := x509.NewCertPool()
	for i, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("parse CA certificate: %w", err)
		}
		if i == len(pair.Certificate)-2 {
			roots.AddCert(cert)
		} else {
			intermediates.AddCert(cert)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return fmt.Errorf("verify certificate chain: %w", err)
	}
	return nil
}

// RenewalDue uses the actual certificate lifetime, which can be shorter than
// the requested TTL when the OpenBao role or issuer imposes a lower limit.
func RenewalDue(certPEM string, now time.Time) bool {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return true
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return true
	}
	window := (leaf.NotAfter.Sub(leaf.NotBefore)) / 3
	if window > 7*24*time.Hour {
		window = 7 * 24 * time.Hour
	}
	return !now.Add(window).Before(leaf.NotAfter)
}

// RenewalDueFor decides renewal per certificate source. ACME certificates are
// renewed with a third of their lifetime left (30 days for Let's Encrypt's
// 90-day certificates), which leaves many retries before expiry. Other sources
// keep RenewalDue's shorter, capped window.
func RenewalDueFor(source, certPEM string, now time.Time) bool {
	if source != "acme" {
		return RenewalDue(certPEM, now)
	}
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return true
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return true
	}
	return !now.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 3).Before(leaf.NotAfter)
}
