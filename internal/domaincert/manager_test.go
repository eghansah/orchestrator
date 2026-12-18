package domaincert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/baoclient"
	"github.com/eghansah/orchestrator/pkg/types"
)

type testSigner struct {
	t         *testing.T
	wrongName bool
}

func (s testSigner) SignCSR(_ context.Context, mount, role, csrPEM, commonName string, ttl time.Duration) (baoclient.SignedCertificate, error) {
	s.t.Helper()
	if mount != "pki" || role != "ingress" || commonName != "app.example.com" || ttl != 24*time.Hour {
		s.t.Fatalf("unexpected sign request: mount=%q role=%q name=%q ttl=%s", mount, role, commonName, ttl)
	}
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil {
		s.t.Fatal("missing CSR")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		s.t.Fatalf("invalid CSR: %v", err)
	}
	now := time.Now()
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Internal Root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTpl, rootTpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		s.t.Fatal(err)
	}
	root, _ := x509.ParseCertificate(rootDER)
	intermediateKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	intermediateTpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Ingress Intermediate"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(180 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	intermediateDER, err := x509.CreateCertificate(rand.Reader, intermediateTpl, root, &intermediateKey.PublicKey, rootKey)
	if err != nil {
		s.t.Fatal(err)
	}
	intermediate, _ := x509.ParseCertificate(intermediateDER)
	name := commonName
	if s.wrongName {
		name = "other.example.com"
	}
	leafTpl := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, intermediate, csr.PublicKey, intermediateKey)
	if err != nil {
		s.t.Fatal(err)
	}
	encode := func(der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	return baoclient.SignedCertificate{Certificate: encode(leafDER), CAChain: []string{encode(intermediateDER), encode(rootDER)}}, nil
}

func TestIssueWithIntermediate(t *testing.T) {
	d := types.Domain{Name: "app.example.com", CertificateSource: "openbao", PKIMount: "pki", PKIRole: "ingress", CertTTLSeconds: 86400}
	issued, err := Issue(context.Background(), testSigner{t: t}, d)
	if err != nil {
		t.Fatal(err)
	}
	if issued.TLSCert == "" || issued.TLSKey == "" || issued.CSR == "" {
		t.Fatal("issued domain lacks certificate, key, or CSR")
	}
	if RenewalDue(issued.TLSCert, time.Now()) {
		t.Fatal("fresh certificate is immediately due for renewal")
	}
	if !RenewalDue(issued.TLSCert, time.Now().Add(20*time.Hour)) {
		t.Fatal("near-expiry certificate was not scheduled for renewal")
	}
}

func TestIssueRejectsWrongHostname(t *testing.T) {
	d := types.Domain{Name: "app.example.com", PKIMount: "pki", PKIRole: "ingress", CertTTLSeconds: 86400}
	if _, err := Issue(context.Background(), testSigner{t: t, wrongName: true}, d); err == nil {
		t.Fatal("certificate for another hostname accepted")
	}
}

func TestRenewalDueForACMERenewsWithAThirdOfTheLifetimeLeft(t *testing.T) {
	notBefore := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cert := testCertPEM(t, notBefore, notBefore.AddDate(0, 0, 90))
	if RenewalDueFor("acme", cert, notBefore.AddDate(0, 0, 59)) {
		t.Fatal("renewed with more than 30 days left")
	}
	if !RenewalDueFor("acme", cert, notBefore.AddDate(0, 0, 61)) {
		t.Fatal("not renewed with fewer than 30 days left")
	}
	// Other sources keep the capped 7-day window.
	if RenewalDueFor("openbao", cert, notBefore.AddDate(0, 0, 61)) {
		t.Fatal("OpenBao window changed")
	}
	if !RenewalDueFor("acme", "", notBefore) {
		t.Fatal("no certificate yet must count as due")
	}
}

func testCertPEM(t *testing.T, notBefore, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "app.example.com"}, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
