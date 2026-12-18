package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/acmecert"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

func acmeServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	if _, err := s.peer.UpdateNodeProtocol("n1", types.ProtocolVersion); err != nil {
		t.Fatal(err)
	}
	return s
}

func acmeCall(t *testing.T, h http.HandlerFunc, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

const acmeOK = `{"enabled":true,"email":"ops@example.com","accept_tos":true,"staging":true}`

func domainByName(t *testing.T, s *Server, name string) types.Domain {
	t.Helper()
	for _, d := range s.peer.State().Domains {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("domain %s not found", name)
	return types.Domain{}
}

func TestCreateACMEDomainWaitsForTheLeader(t *testing.T) {
	s := acmeServer(t)
	w := acmeCall(t, s.handleCreateDomain, "", `{"name":"app.example.com","certificate_source":"acme","acme":`+acmeOK+`}`)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	d := domainByName(t, s, "app.example.com")
	if d.CertificateSource != "acme" || d.ACMEEmail != "ops@example.com" || d.ACMEDirectory != acmecert.StagingDirectory ||
		!d.ACMEForceRenew || !d.Enabled || d.TLSCert != "" {
		t.Fatalf("unexpected domain: %+v", d)
	}
	// Status is shown, key material and the pending challenge are not.
	body := w.Body.String()
	for _, secret := range []string{"account_key", "tls_key", "key_auth", "token"} {
		if strings.Contains(body, secret) {
			t.Errorf("response exposes %q: %s", secret, body)
		}
	}
	var out domainJSON
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.ACME == nil || !out.ACME.Pending || out.ACME.Email != "ops@example.com" {
		t.Fatalf("status = %+v", out.ACME)
	}
}

func TestACMERequestsAreValidated(t *testing.T) {
	s := acmeServer(t)
	for name, tc := range map[string]struct{ domain, acme string }{
		"no terms":     {"a.example.com", `{"enabled":true,"email":"ops@example.com"}`},
		"no email":     {"a.example.com", `{"enabled":true,"accept_tos":true}`},
		"bad email":    {"a.example.com", `{"enabled":true,"email":"not an email","accept_tos":true}`},
		"wildcard":     {"*.example.com", acmeOK},
		"ip address":   {"10.1.2.3", acmeOK},
		"http CA":      {"a.example.com", `{"enabled":true,"email":"ops@example.com","accept_tos":true,"directory":"http://ca.example.com/dir"}`},
		"single label": {"intranet", acmeOK},
	} {
		w := acmeCall(t, s.handleCreateDomain, "", `{"name":"`+tc.domain+`","certificate_source":"acme","acme":`+tc.acme+`}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(s.peer.State().Domains) != 0 {
		t.Fatal("a refused request created a domain")
	}
}

func TestManualDomainSwitchesToACMEAndBack(t *testing.T) {
	s := acmeServer(t)
	cert, key, _ := generateSelfSignedCert("app.example.com")
	if w := acmeCall(t, s.handleCreateDomain, "", `{"name":"app.example.com","tls_cert":`+jsonStr(cert)+`,"tls_key":`+jsonStr(key)+`}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	id := domainByName(t, s, "app.example.com").ID

	if w := acmeCall(t, s.handleSetDomainACME, id, acmeOK); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	d := s.peer.State().Domains[id]
	if d.CertificateSource != "acme" || !d.ACMEForceRenew || d.TLSCert != cert {
		t.Fatalf("the current certificate must stay until the new one arrives, and issuance must be forced: %+v", d)
	}

	// While ACME manages the certificate, manual replacements are refused.
	for name, h := range map[string]http.HandlerFunc{"import": s.handleImportDomainCert, "regenerate": s.handleRegenerateDomainKeys} {
		if w := acmeCall(t, h, id, `{"tls_cert":"x"}`); w.Code != http.StatusBadRequest {
			t.Errorf("%s while ACME-managed: %d", name, w.Code)
		}
	}
	if w := acmeCall(t, s.handleUpdateDomain, id, `{"tls_key":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("key upload while ACME-managed: %d", w.Code)
	}

	// Turning it off keeps the certificate and drops every ACME field.
	if w := acmeCall(t, s.handleSetDomainACME, id, `{"enabled":false}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	d = s.peer.State().Domains[id]
	if d.CertificateSource != "manual" || d.TLSCert != cert || d.ACMEEmail != "" || d.ACMEForceRenew || d.ACMEAccountKey != "" {
		t.Fatalf("not returned to manual: %+v", d)
	}
}

func TestRenewACMEDomainClearsBackoff(t *testing.T) {
	s := acmeServer(t)
	acmeCall(t, s.handleCreateDomain, "", `{"name":"app.example.com","certificate_source":"acme","acme":`+acmeOK+`}`)
	d := domainByName(t, s, "app.example.com")
	d.ACMEForceRenew, d.ACMEFailures, d.ACMELastError = false, 4, "boom"
	d.ACMERetryAfter = d.CreatedAt.AddDate(0, 0, 1)
	if err := s.peer.ApplyDomain(d); err != nil {
		t.Fatal(err)
	}
	if w := acmeCall(t, s.handleRenewDomainOpenBao, d.ID, ""); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := s.peer.State().Domains[d.ID]
	if !got.ACMEForceRenew || got.ACMEFailures != 0 || got.ACMELastError != "" || !got.ACMERetryAfter.IsZero() {
		t.Fatalf("renew did not reset the backoff: %+v", got)
	}
}

func TestRenamingACMEDomainDropsTheOldCertificate(t *testing.T) {
	s := acmeServer(t)
	cert, key, _ := generateSelfSignedCert("app.example.com")
	s.peer.ApplyDomain(types.Domain{ID: "d1", Name: "app.example.com", TLSCert: cert, TLSKey: key, Enabled: true, CertificateSource: "acme", ACMEEmail: "ops@example.com"})
	if w := acmeCall(t, s.handleUpdateDomain, "d1", `{"name":"new.example.com"}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	d := s.peer.State().Domains["d1"]
	if d.Name != "new.example.com" || d.TLSCert != "" || d.TLSKey != "" || !d.ACMEForceRenew {
		t.Fatalf("a certificate for the old name must not be served under the new one: %+v", d)
	}
}

func TestImportACMEDomainIsIssuedHere(t *testing.T) {
	s := acmeServer(t)
	rep := s.applyBundle(t.Context(), bundleWithDomain(types.Domain{Name: "app.example.com", Enabled: true, CertificateSource: "acme",
		ACMEEmail: "ops@example.com", ACMEDirectory: acmecert.StagingDirectory, ACMEAccountKey: "must-not-travel"}), false)
	if len(rep.Errors) != 0 {
		t.Fatal(rep.Errors)
	}
	d := domainByName(t, s, "app.example.com")
	if d.CertificateSource != "acme" || d.ACMEEmail != "ops@example.com" || !d.ACMEForceRenew || d.ACMEAccountKey != "" {
		t.Fatalf("%+v", d)
	}
}

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

func bundleWithDomain(d types.Domain) *export.Bundle {
	b := export.FromState(internraft.ClusterState{Domains: map[string]types.Domain{d.ID: d}})
	return &b
}
