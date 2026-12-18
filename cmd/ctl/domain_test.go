package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type recorded struct {
	path string
	body map[string]any
}

// stubConsole serves the two web console endpoints ctl domain uses and records
// what it was sent.
func stubConsole(t *testing.T) (string, func() []recorded) {
	t.Helper()
	var mu sync.Mutex
	var got []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/domains" {
			_, _ = w.Write([]byte(`[{"id":"d1","name":"app.example.com","enabled":true,"csr":"-----BEGIN CERTIFICATE REQUEST-----\nabc\n-----END CERTIFICATE REQUEST-----\n","certificate_source":"acme","acme":{"email":"o@e.com","pending":true}}]`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		rec := recorded{path: r.URL.Path}
		_ = json.Unmarshal(raw, &rec.body)
		mu.Lock()
		got = append(got, rec)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"d1","name":"app.example.com"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []recorded { mu.Lock(); defer mu.Unlock(); return got }
}

func TestDomainCreateACMESendsTheACMEBlock(t *testing.T) {
	base, sent := stubConsole(t)
	domainCreateCmd(base, []string{"new.example.com", "--acme", "--email", "o@e.com", "--accept-tos", "--staging"})
	reqs := sent()
	if len(reqs) != 1 || reqs[0].path != "/api/domains" || reqs[0].body["name"] != "new.example.com" || reqs[0].body["certificate_source"] != "acme" {
		t.Fatalf("%+v", reqs)
	}
	a, _ := reqs[0].body["acme"].(map[string]any)
	if a["email"] != "o@e.com" || a["staging"] != true || a["accept_tos"] != true || a["enabled"] != true {
		t.Fatalf("acme block: %+v", a)
	}
}

func TestDomainCertAndRenewResolveTheNameToItsID(t *testing.T) {
	base, sent := stubConsole(t)
	domainCertCmd(base, []string{"APP.example.com", "--acme", "--email", "o@e.com", "--accept-tos"})
	domainCertCmd(base, []string{"app.example.com", "--off"})
	domainRenewCmd(base, []string{"app.example.com"})
	reqs := sent()
	if len(reqs) != 3 || reqs[0].path != "/api/domains/d1/acme" || reqs[1].path != "/api/domains/d1/acme" || reqs[2].path != "/api/domains/d1/renew" {
		t.Fatalf("%+v", reqs)
	}
	if reqs[1].body["enabled"] != false {
		t.Fatalf("--off body: %+v", reqs[1].body)
	}
}

func TestAcmeDone(t *testing.T) {
	type st = struct {
		Email       string `json:"email"`
		Directory   string `json:"directory"`
		Pending     bool   `json:"pending"`
		Failures    uint32 `json:"failures"`
		LastError   string `json:"last_error"`
		LastAttempt int64  `json:"last_attempt"`
		RetryAfter  int64  `json:"retry_after"`
	}
	if done, _ := acmeDone(domainInfo{}); !done {
		t.Error("a non-ACME domain has nothing to wait for")
	}
	if done, _ := acmeDone(domainInfo{ACME: &st{Pending: true}}); done {
		t.Error("pending reported as done")
	}
	if done, fail := acmeDone(domainInfo{ACME: &st{Pending: true, LastError: "boom"}}); done || fail != "boom" {
		t.Errorf("failure not reported: %v %q", done, fail)
	}
	if done, _ := acmeDone(domainInfo{ACME: &st{}}); !done {
		t.Error("issued reported as pending")
	}
}

func TestDomainCSRWritesTheRequestToAFile(t *testing.T) {
	base, _ := stubConsole(t)
	out := filepath.Join(t.TempDir(), "app.csr")
	domainCSRCmd(base, []string{"app.example.com", "--output", out})
	got, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(got), "BEGIN CERTIFICATE REQUEST") {
		t.Fatalf("%q %v", got, err)
	}
}

func TestDomainImportCertPostsTheCertificate(t *testing.T) {
	base, sent := stubConsole(t)
	file := filepath.Join(t.TempDir(), "signed.pem")
	if err := os.WriteFile(file, []byte("-----BEGIN CERTIFICATE-----\nxyz\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	domainImportCertCmd(base, []string{"app.example.com", "--cert", file})
	reqs := sent()
	if len(reqs) != 1 || reqs[0].path != "/api/domains/d1/import-cert" || !strings.Contains(reqs[0].body["tls_cert"].(string), "BEGIN CERTIFICATE") {
		t.Fatalf("%+v", reqs)
	}
}
