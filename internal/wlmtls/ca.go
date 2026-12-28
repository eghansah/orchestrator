// Package wlmtls implements workload-to-workload mTLS: the workload CA, the
// policy, what each node's proxies should do, and the HAProxy configuration.
// See docs/workload-mtls.md.
package wlmtls

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// TrustDomain is the SPIFFE trust domain of workload certificates. The CA is
// separate from public domain certificates and from node certificates.
const TrustDomain = "workload.orchestrator"

// ServerNameSuffix marks the SNI of a connection from another proxy, which is
// how a proxy that also accepts plaintext tells the two apart.
const ServerNameSuffix = ".wl.internal"

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?)*$`)

// ServerName is the DNS SAN a caller verifies for identity. Identities that
// are not plain lower-case DNS names get a hash, so that two cannot collide.
func ServerName(identity string) string {
	if len(identity) <= 190 && dnsLabel.MatchString(identity) {
		return identity + ServerNameSuffix
	}
	sum := sha256.Sum256([]byte(identity))
	return "x-" + hex.EncodeToString(sum[:12]) + ServerNameSuffix
}

func serial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
}

func pemBlock(typ string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
}

func keyPEM(k *ecdsa.PrivateKey) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return "", err
	}
	return pemBlock("PRIVATE KEY", der), nil
}

// NewCA creates a workload CA valid for five years.
func NewCA(now time.Time) (types.WorkloadCA, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return types.WorkloadCA{}, err
	}
	sn, err := serial()
	if err != nil {
		return types.WorkloadCA{}, err
	}
	id := hex.EncodeToString(sn.Bytes()[:6])
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: "orchestrator workload CA " + id},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(5, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		return types.WorkloadCA{}, err
	}
	kp, err := keyPEM(k)
	if err != nil {
		return types.WorkloadCA{}, err
	}
	return types.WorkloadCA{ID: id, CertPEM: pemBlock("CERTIFICATE", der), KeyPEM: kp, CreatedAt: now}, nil
}

// NewKeyAndCSR makes a fresh key, which stays on this node, and a request for
// it. The request names nothing: the signer decides the identity.
func NewKeyAndCSR() (key, csr string, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	if err != nil {
		return "", "", err
	}
	key, err = keyPEM(k)
	return key, pemBlock("CERTIFICATE REQUEST", der), err
}

// Sign issues a certificate for identity to the key in csrPEM. replica names
// the one instance holding it, for logs.
func Sign(ca types.WorkloadCA, csrPEM, identity, replica string, ttl time.Duration, now time.Time) (string, error) {
	cb, _ := pem.Decode([]byte(ca.CertPEM))
	kb, _ := pem.Decode([]byte(ca.KeyPEM))
	rb, _ := pem.Decode([]byte(csrPEM))
	if cb == nil || kb == nil || rb == nil {
		return "", errors.New("malformed PEM")
	}
	caCert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return "", err
	}
	caKey, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return "", err
	}
	signer, ok := caKey.(crypto.Signer)
	if !ok {
		return "", errors.New("CA key cannot sign")
	}
	csr, err := x509.ParseCertificateRequest(rb.Bytes)
	if err != nil {
		return "", err
	}
	if err := csr.CheckSignature(); err != nil {
		return "", fmt.Errorf("certificate request signature: %w", err)
	}
	sn, err := serial()
	if err != nil {
		return "", err
	}
	uri := &url.URL{Scheme: "spiffe", Host: TrustDomain, Path: "/workload/" + strings.ReplaceAll(identity, ":", "/")}
	tmpl := &x509.Certificate{
		SerialNumber: sn,
		Subject:      pkix.Name{CommonName: identity, OrganizationalUnit: []string{replica}},
		DNSNames:     []string{ServerName(identity)},
		URIs:         []*url.URL{uri},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, csr.PublicKey, signer)
	if err != nil {
		return "", err
	}
	return pemBlock("CERTIFICATE", der), nil
}

// CertInfo is what renewal needs to know about an issued certificate.
type CertInfo struct {
	Serial   string
	Identity string
	Replica  string
	NotAfter time.Time
}

// Inspect reads the first certificate in pemData.
func Inspect(pemData []byte) (CertInfo, *x509.Certificate, error) {
	b, _ := pem.Decode(pemData)
	if b == nil || b.Type != "CERTIFICATE" {
		return CertInfo{}, nil, errors.New("no certificate")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return CertInfo{}, nil, err
	}
	info := CertInfo{Serial: c.SerialNumber.Text(16), Identity: c.Subject.CommonName, NotAfter: c.NotAfter}
	if len(c.Subject.OrganizationalUnit) > 0 {
		info.Replica = c.Subject.OrganizationalUnit[0]
	}
	return info, c, nil
}

// NeedsRenewal reports whether cert must be replaced: it is missing, wrong,
// near its end, or not issued by the signing CA.
func NeedsRenewal(certPEM []byte, identity, replica string, signing types.WorkloadCA, renewBefore time.Duration, now time.Time) bool {
	info, cert, err := Inspect(certPEM)
	if err != nil || info.Identity != identity || info.Replica != replica || !now.Add(renewBefore).Before(info.NotAfter) {
		return true
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(signing.CertPEM))
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return err != nil
}
