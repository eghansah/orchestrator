package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/acmecert"
	"github.com/eghansah/orchestrator/internal/acmecert/acmetest"
	"github.com/eghansah/orchestrator/internal/domaincert"
	"github.com/eghansah/orchestrator/internal/ingresscfg"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// acmeFixture wires a real (in-memory) Raft peer to a fake CA. The CA fetches
// its challenge from the ingress config file the orchestrator writes, which is
// where ingressd reads it, so the whole path through Raft is exercised.
func acmeFixture(t *testing.T) (*internraft.Peer, *acmetest.CA) {
	t.Helper()
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })

	dataDir := t.TempDir()
	ca := acmetest.New(t, func(host, token string) (string, bool) {
		if err := ingresscfg.Write(dataDir, peer.State(), nil); err != nil {
			t.Error(err)
		}
		raw, err := os.ReadFile(ingresscfg.ConfigPath(dataDir))
		if err != nil {
			t.Error(err)
		}
		var cfg ingresscfg.Config
		_ = json.Unmarshal(raw, &cfg)
		for _, c := range cfg.ACMEChallenges {
			if c.Host == host && c.Token == token {
				return c.KeyAuth, true
			}
		}
		return "", false
	})
	oldClient, oldWait := acmeHTTPClient, acmeChallengePropagation
	acmeHTTPClient, acmeChallengePropagation = ca.Client(), 0
	t.Cleanup(func() { acmeHTTPClient, acmeChallengePropagation = oldClient, oldWait })

	d := types.Domain{ID: "d1", Name: "app.example.com", Enabled: true, CertificateSource: "acme",
		ACMEEmail: "ops@example.com", ACMEDirectory: ca.URL("/directory"), ACMEForceRenew: true}
	if err := peer.ApplyDomain(d); err != nil {
		t.Fatal(err)
	}
	return peer, ca
}

func TestIssueACMEDomainStoresCertificateAndClearsChallenge(t *testing.T) {
	peer, ca := acmeFixture(t)
	issueACMEDomain(context.Background(), peer, peer.State().Domains["d1"])

	d := peer.State().Domains["d1"]
	if d.TLSCert == "" || d.TLSKey == "" || d.CSR == "" || d.ACMEAccountKey == "" {
		t.Fatalf("certificate was not stored: %+v", d)
	}
	if d.ACMEForceRenew || d.ACMEToken != "" || d.ACMEKeyAuth != "" || d.ACMELastError != "" || d.ACMEFailures != 0 {
		t.Fatalf("state not reset after success: %+v", d)
	}
	if err := domaincert.ValidateIssued(d.Name, d.TLSCert, d.TLSKey); err != nil {
		t.Fatal(err)
	}
	if acmeDue(d, time.Now()) {
		t.Fatal("a fresh certificate is due again")
	}
	if !acmeDue(d, time.Now().AddDate(0, 0, 61)) {
		t.Fatal("renewal not due with under 30 days left")
	}
	if ca.NewAccounts != 1 {
		t.Fatalf("accounts: %d", ca.NewAccounts)
	}

	// Renewing reuses the account.
	d.ACMEForceRenew = true
	if err := peer.ApplyDomain(d); err != nil {
		t.Fatal(err)
	}
	issueACMEDomain(context.Background(), peer, d)
	if ca.NewAccounts != 1 || ca.NewOrders != 2 || peer.State().Domains["d1"].TLSCert == d.TLSCert {
		t.Fatalf("accounts %d orders %d; certificate must be replaced", ca.NewAccounts, ca.NewOrders)
	}
}

func TestFailedACMEAttemptKeepsCertificateAndBacksOff(t *testing.T) {
	peer, ca := acmeFixture(t)
	issueACMEDomain(context.Background(), peer, peer.State().Domains["d1"]) // first certificate
	good := peer.State().Domains["d1"]

	ca.FailChallenges = true
	good.ACMEForceRenew = true
	if err := peer.ApplyDomain(good); err != nil {
		t.Fatal(err)
	}
	issueACMEDomain(context.Background(), peer, good)

	d := peer.State().Domains["d1"]
	if d.TLSCert != good.TLSCert || d.TLSKey != good.TLSKey {
		t.Fatal("a failed renewal replaced the working certificate")
	}
	if d.ACMEFailures != 1 || d.ACMELastError == "" || d.ACMEToken != "" || d.ACMEKeyAuth != "" {
		t.Fatalf("failure not recorded cleanly: %+v", d)
	}
	if wait := time.Until(d.ACMERetryAfter); wait < 4*time.Minute || wait > 6*time.Minute {
		t.Fatalf("first retry in %v, want about 5 minutes", wait)
	}
	if acmeDue(d, time.Now()) {
		t.Fatal("retried before the backoff ended")
	}
	if !acmeDue(d, time.Now().Add(6*time.Minute)) {
		t.Fatal("not retried after the backoff")
	}
	if acmecert.Backoff(2) != 10*time.Minute {
		t.Fatal("backoff must double")
	}
}

func TestAcmeDueIgnoresDisabledAndOtherSources(t *testing.T) {
	now := time.Now()
	for name, d := range map[string]types.Domain{
		"disabled": {CertificateSource: "acme", Enabled: false, ACMEForceRenew: true},
		"manual":   {CertificateSource: "manual", Enabled: true, ACMEForceRenew: true},
		"openbao":  {CertificateSource: "openbao", Enabled: true},
	} {
		if acmeDue(d, now) {
			t.Errorf("%s domain scheduled for ACME", name)
		}
	}
	if !acmeDue(types.Domain{CertificateSource: "acme", Enabled: true}, now) {
		t.Error("an ACME domain without a certificate must be due")
	}
}

func TestIssueIgnoresDomainThatLeftACMEMidOrder(t *testing.T) {
	peer, _ := acmeFixture(t)
	d := peer.State().Domains["d1"]
	manual := d
	manual.CertificateSource = "manual"
	if err := peer.ApplyDomain(manual); err != nil {
		t.Fatal(err)
	}
	issueACMEDomain(context.Background(), peer, d) // the loop still holds the old record
	if got := peer.State().Domains["d1"]; got.TLSCert != "" || got.CertificateSource != "manual" {
		t.Fatalf("a domain turned to manual got an ACME certificate: %+v", got)
	}
}
