package webui

import (
	"strings"
	"testing"
)

func TestValidateDomainCertificateRejectsWrongHostname(t *testing.T) {
	cert, key, err := generateSelfSignedCert("app.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateDomainCertificate("app.example.com", cert, key); err != nil {
		t.Fatalf("matching certificate rejected: %v", err)
	}
	if err := validateDomainCertificate("other.example.com", cert, key); err == nil || !strings.Contains(err.Error(), "does not cover") {
		t.Fatalf("wrong hostname accepted: %v", err)
	}
}
