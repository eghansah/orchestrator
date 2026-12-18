package acmecert

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/acmecert/acmetest"
	"github.com/eghansah/orchestrator/pkg/types"
)

// served stands in for ingressd: it holds what the presenter published and
// answers the CA's challenge fetch from it.
type served struct {
	mu    sync.Mutex
	host  string
	token string
	auth  string
}

func (s *served) Present(_ context.Context, token, keyAuth string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token, s.auth = token, keyAuth
	return nil
}

func (s *served) answer(host, token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auth, host == s.host && token == s.token
}

func testIssue(t *testing.T, ca *acmetest.CA, d types.Domain, s *served) (Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.ACMEDirectory = ca.URL("/directory")
	return Issue(ctx, d, s, Options{HTTPClient: ca.Client(), SaveAccountKey: func(string) error { return nil }})
}

func TestIssueObtainsValidatedCertificate(t *testing.T) {
	s := &served{host: "app.example.com"}
	ca := acmetest.New(t, s.answer)
	var saved string
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Issue(ctx, types.Domain{Name: "app.example.com", ACMEEmail: "ops@example.com", ACMEDirectory: ca.URL("/directory")}, s,
		Options{HTTPClient: ca.Client(), SaveAccountKey: func(k string) error { saved = k; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Chain, "BEGIN CERTIFICATE") || !strings.Contains(res.Key, "PRIVATE KEY") || !strings.Contains(res.CSR, "CERTIFICATE REQUEST") {
		t.Fatalf("incomplete result: %+v", res)
	}
	if saved == "" || saved != res.AccountKey {
		t.Fatal("a new account key must be saved before it is used and returned")
	}
	if !ValidToken(s.token, s.auth) {
		t.Fatalf("published challenge %q / %q is not valid", s.token, s.auth)
	}
	if ca.NewAccounts != 1 || ca.NewOrders != 1 {
		t.Fatalf("accounts=%d orders=%d", ca.NewAccounts, ca.NewOrders)
	}
}

func TestIssueReusesAccountKey(t *testing.T) {
	s := &served{host: "app.example.com"}
	ca := acmetest.New(t, s.answer)
	d := types.Domain{Name: "app.example.com", ACMEEmail: "ops@example.com"}
	first, err := testIssue(t, ca, d, s)
	if err != nil {
		t.Fatal(err)
	}
	d.ACMEAccountKey = first.AccountKey
	second, err := testIssue(t, ca, d, s)
	if err != nil {
		t.Fatal(err)
	}
	if ca.NewAccounts != 1 {
		t.Fatalf("renewal registered a second account (%d)", ca.NewAccounts)
	}
	if second.AccountKey != first.AccountKey || second.Key == first.Key {
		t.Fatal("renewal must keep the account key and use a fresh certificate key")
	}
}

func TestIssueFailsWhenChallengeNotServed(t *testing.T) {
	s := &served{host: "elsewhere.example.com"} // CA fetches a host nobody answers for
	ca := acmetest.New(t, s.answer)
	_, err := testIssue(t, ca, types.Domain{Name: "app.example.com", ACMEEmail: "ops@example.com"}, s)
	if err == nil || !strings.Contains(err.Error(), "validation") {
		t.Fatalf("want a validation failure, got %v", err)
	}
}

func TestIssueStopsWhenChallengeCannotBePublished(t *testing.T) {
	ca := acmetest.New(t, func(string, string) (string, bool) { return "", false })
	pres := presenterFunc(func(context.Context, string, string) error { return errors.New("raft is down") })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := Issue(ctx, types.Domain{Name: "app.example.com", ACMEEmail: "ops@example.com", ACMEDirectory: ca.URL("/directory")}, pres,
		Options{HTTPClient: ca.Client(), SaveAccountKey: func(string) error { return nil }})
	if err == nil || !strings.Contains(err.Error(), "raft is down") {
		t.Fatalf("got %v", err)
	}
}

type presenterFunc func(context.Context, string, string) error

func (f presenterFunc) Present(ctx context.Context, token, keyAuth string) error {
	return f(ctx, token, keyAuth)
}

func TestIssueRequiresEmailAndHTTPSDirectory(t *testing.T) {
	if _, err := Issue(context.Background(), types.Domain{Name: "a.example.com"}, &served{}, Options{}); err == nil {
		t.Fatal("missing email accepted")
	}
	d := types.Domain{Name: "a.example.com", ACMEEmail: "x@example.com", ACMEDirectory: "http://ca.example.com/dir"}
	if _, err := Issue(context.Background(), d, &served{}, Options{}); err == nil {
		t.Fatal("plain-http directory accepted")
	}
}

func TestValidToken(t *testing.T) {
	tok := strings.Repeat("a", 43)
	auth := tok + "." + strings.Repeat("B", 43)
	if !ValidToken(tok, auth) {
		t.Fatal("well-formed challenge rejected")
	}
	for _, c := range []struct{ token, auth string }{
		{tok, tok + ".short"},
		{tok, strings.Repeat("c", 43) + "." + strings.Repeat("B", 43)}, // key auth for another token
		{tok + `"`, auth},
		{tok, auth + "\nhttp-request deny"},
		{"", ""},
	} {
		if ValidToken(c.token, c.auth) {
			t.Errorf("accepted %q / %q", c.token, c.auth)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"app.example.com", "a.b.c.example.org"} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "*.example.com", "localhost", "10.0.0.1", "a b.example.com", "a.example.com/x"} {
		if ValidateName(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestBackoff(t *testing.T) {
	want := map[uint32]time.Duration{0: 0, 1: 5 * time.Minute, 2: 10 * time.Minute, 3: 20 * time.Minute, 20: 6 * time.Hour}
	for n, d := range want {
		if got := Backoff(n); got != d {
			t.Errorf("Backoff(%d) = %v, want %v", n, got, d)
		}
	}
}
