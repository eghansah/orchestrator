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

	"github.com/eghansah/orchestrator/internal/apitoken"
)

// fakeConsole is the part of the web console that ctl login uses.
type fakeConsole struct {
	t        *testing.T
	mu       sync.Mutex
	mfa      bool
	issued   int
	revoked  []string
	created  []map[string]any
	sessions map[string]bool
	logouts  int
	secrets  map[string]string // token id → secret token
}

func newFakeConsole(t *testing.T, mfa bool) (*fakeConsole, string) {
	t.Helper()
	f := &fakeConsole{t: t, mfa: mfa, sessions: map[string]bool{}, secrets: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeConsole) reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeConsole) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.URL.Path == "/api/auth/login":
		if body["username"] != "alice" || body["password"] != "s3cret" {
			f.reply(w, 401, map[string]string{"error": "invalid credentials"})
			return
		}
		if f.mfa {
			f.reply(w, 200, map[string]string{"status": "mfa_required", "pending_token": "pend-1"})
			return
		}
		f.reply(w, 200, map[string]string{"token": f.newSession()})
	case r.URL.Path == "/api/auth/mfa":
		if body["pending_token"] != "pend-1" || body["code"] != "123456" {
			f.reply(w, 401, map[string]string{"error": "invalid MFA code"})
			return
		}
		f.reply(w, 200, map[string]string{"token": f.newSession()})
	case r.URL.Path == "/api/auth/logout":
		f.logouts++
		delete(f.sessions, bearer)
		f.reply(w, 200, map[string]bool{"ok": true})
	case r.URL.Path == "/api/tokens" && r.Method == http.MethodPost:
		if !f.sessions[bearer] && !f.validToken(bearer) {
			f.reply(w, 401, map[string]string{"error": "invalid or missing token"})
			return
		}
		f.created = append(f.created, body)
		f.issued++
		id := strings.Repeat(string(rune('a'+f.issued)), 16)
		secret := "orct_" + id + "." + strings.Repeat("0", 63) + string(rune('0'+f.issued))
		f.secrets[id] = secret
		f.reply(w, 200, map[string]any{"id": id, "name": body["name"], "role": body["role"], "token": secret, "expires_at": 1900000000})
	case strings.HasPrefix(r.URL.Path, "/api/tokens/") && strings.HasSuffix(r.URL.Path, "/revoke"):
		if !f.validToken(bearer) {
			f.reply(w, 401, map[string]string{"error": "invalid or missing token"})
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/tokens/"), "/revoke")
		if _, ok := f.secrets[id]; !ok {
			f.reply(w, 404, map[string]string{"error": "token not found"})
			return
		}
		f.revoked = append(f.revoked, id)
		delete(f.secrets, id)
		f.reply(w, 200, map[string]bool{"revoked": true})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeConsole) newSession() string {
	tok := "sess-" + string(rune('a'+len(f.sessions)+f.logouts))
	f.sessions[tok] = true
	return tok
}

func (f *fakeConsole) validToken(tok string) bool {
	id, ok := apitoken.ID(tok)
	return ok && f.secrets[id] == tok
}

// isolate points the config at a temp home and clears ctl's globals.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ORCHESTRATOR_TOKEN", "")
	t.Setenv("ORCHESTRATOR_CONTEXT", "")
	jsonOutput = false
	activeContext, activeContextData = "", ctlContext{}
	adminToken = ""
	return home
}

// withStdin feeds text to the code under test as standard input.
func withStdin(t *testing.T, text string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

func readConfig(t *testing.T) ctlConfig {
	t.Helper()
	cfg, err := loadCtlConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func login(t *testing.T, url, ctx string, extra func(*loginOpts)) {
	t.Helper()
	o := loginOpts{context: ctx, user: "alice", web: url, role: "admin", expiresDays: 30, passwordStdin: true, name: "laptop"}
	if extra != nil {
		extra(&o)
	}
	credentialLogin("127.0.0.1:7946", url, o)
}

func TestLoginSavesATokenFileAndAContext(t *testing.T) {
	home := isolate(t)
	f, url := newFakeConsole(t, false)
	withStdin(t, "s3cret\n")
	login(t, url, "prod", nil)

	cfg := readConfig(t)
	c, ok := cfg.Contexts["prod"]
	if !ok || c.Server != "127.0.0.1:7946" || c.Web != url || cfg.Current != "prod" {
		t.Fatalf("config = %+v", cfg)
	}
	// The token is in its own owner-only file; the config only points at it.
	want := filepath.Join(home, ".config", "orchestrator", "tokens", "prod")
	if c.TokenFile != want {
		t.Fatalf("token file %q, want %q", c.TokenFile, want)
	}
	info, err := os.Stat(want)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", info, err)
	}
	tok, _ := readTokenFile(want)
	if !strings.HasPrefix(tok, "orct_") || f.secrets[mustID(t, tok)] != tok {
		t.Fatalf("saved token %q is not the issued one", tok)
	}
	raw, _ := os.ReadFile(filepath.Join(home, ".config", "orchestrator", "ctl.json"))
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), "s3cret") {
		t.Fatalf("ctl.json holds a secret: %s", raw)
	}
	// What was asked of the server, and the short-lived session is closed.
	req := f.created[0]
	if req["name"] != "laptop" || req["role"] != "admin" || req["expires_days"] != float64(30) {
		t.Fatalf("token request: %+v", req)
	}
	if f.logouts != 1 {
		t.Fatalf("session logouts = %d", f.logouts)
	}
}

func mustID(t *testing.T, tok string) string {
	t.Helper()
	id, ok := apitoken.ID(tok)
	if !ok {
		t.Fatalf("not an API token: %q", tok)
	}
	return id
}

func TestLoginAsksForTheMFACode(t *testing.T) {
	isolate(t)
	_, url := newFakeConsole(t, true)
	withStdin(t, "s3cret\n123456\n")
	login(t, url, "prod", nil)
	if readConfig(t).Contexts["prod"].TokenFile == "" {
		t.Fatal("no token saved after MFA")
	}
}

func TestLoginTwiceReplacesAndRevokesTheOldToken(t *testing.T) {
	isolate(t)
	f, url := newFakeConsole(t, false)
	withStdin(t, "s3cret\n")
	login(t, url, "prod", nil)
	first, _ := readTokenFile(readConfig(t).Contexts["prod"].TokenFile)

	withStdin(t, "s3cret\n")
	login(t, url, "prod", nil)
	second, _ := readTokenFile(readConfig(t).Contexts["prod"].TokenFile)
	if first == second {
		t.Fatal("the token was not replaced")
	}
	if len(f.revoked) != 1 || f.revoked[0] != mustID(t, first) {
		t.Fatalf("revoked %v, want the first token %s", f.revoked, mustID(t, first))
	}
	if len(readConfig(t).Contexts) != 1 {
		t.Fatal("logging in again must update the entry, not add one")
	}

	// --keep-old leaves the previous token alone.
	withStdin(t, "s3cret\n")
	login(t, url, "prod", func(o *loginOpts) { o.keepOld = true })
	if len(f.revoked) != 1 {
		t.Fatalf("--keep-old revoked %v", f.revoked)
	}
}

func TestOnlyTheFirstContextBecomesCurrent(t *testing.T) {
	isolate(t)
	_, url := newFakeConsole(t, false)
	withStdin(t, "s3cret\n")
	login(t, url, "prod", nil)
	withStdin(t, "s3cret\n")
	login(t, url, "staging", nil)
	if cfg := readConfig(t); cfg.Current != "prod" || len(cfg.Contexts) != 2 {
		t.Fatalf("a second login must not redirect later commands: %+v", cfg)
	}
	withStdin(t, "s3cret\n")
	login(t, url, "staging", func(o *loginOpts) { o.use = true })
	if readConfig(t).Current != "staging" {
		t.Fatal("--use did not switch")
	}
}

func TestLogoutRevokesAndDeletesTheTokenButKeepsTheContext(t *testing.T) {
	isolate(t)
	f, url := newFakeConsole(t, false)
	withStdin(t, "s3cret\n")
	login(t, url, "prod", nil)
	cfg := readConfig(t)
	tok, _ := readTokenFile(cfg.Contexts["prod"].TokenFile)
	activeContext, activeContextData = "prod", cfg.Contexts["prod"]

	logoutCmd(url, nil)
	if len(f.revoked) != 1 || f.revoked[0] != mustID(t, tok) {
		t.Fatalf("revoked %v", f.revoked)
	}
	if _, err := os.Stat(cfg.Contexts["prod"].TokenFile); !os.IsNotExist(err) {
		t.Fatal("token file still there")
	}
	got := readConfig(t).Contexts["prod"]
	if got.Server == "" || got.TokenFile != "" {
		t.Fatalf("context after logout: %+v", got)
	}
}

func TestPasswordsAreNotSentOverPlainHTTPToOtherMachines(t *testing.T) {
	for web, insecure := range map[string]bool{"http://10.0.0.5:7948": false, "http://orch.example.com:7948": false} {
		if webSecurityError(web, insecure) == nil {
			t.Errorf("%s accepted", web)
		}
	}
	for _, ok := range []string{"https://10.0.0.5:7948", "http://localhost:7948", "http://127.0.0.1:7948", "http://[::1]:7948"} {
		if err := webSecurityError(ok, false); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	if webSecurityError("http://10.0.0.5:7948", true) != nil {
		t.Error("--insecure-http ignored")
	}
}

func TestPickContext(t *testing.T) {
	t.Setenv("ORCHESTRATOR_CONTEXT", "")
	cfg := ctlConfig{Current: "prod", Contexts: map[string]ctlContext{
		"prod":    {Server: "10.0.0.5:7946"},
		"staging": {Server: "10.0.1.5:7946"},
	}}
	pick := func(flagName, server string, given bool) (string, error) {
		p, err := pickContext(cfg, flagName, server, given)
		return p.name, err
	}
	if n, _ := pick("", "localhost:7946", false); n != "prod" {
		t.Errorf("current context not used: %q", n)
	}
	if n, _ := pick("staging", "localhost:7946", false); n != "staging" {
		t.Errorf("--context not used: %q", n)
	}
	if _, err := pick("nope", "localhost:7946", false); err == nil {
		t.Error("an unknown --context must be an error")
	}
	// --server to another cluster must not carry the context's token along.
	if n, _ := pick("", "10.9.9.9:7946", true); n != "" {
		t.Errorf("context used for a different --server: %q", n)
	}
	if n, _ := pick("", "10.0.0.5:7946", true); n != "prod" {
		t.Errorf("--server matching the context should keep it: %q", n)
	}
	t.Setenv("ORCHESTRATOR_CONTEXT", "staging")
	if n, _ := pick("", "localhost:7946", false); n != "staging" {
		t.Errorf("ORCHESTRATOR_CONTEXT not used: %q", n)
	}
	t.Setenv("ORCHESTRATOR_CONTEXT", "gone")
	if _, err := pick("", "localhost:7946", false); err == nil {
		t.Error("an unknown ORCHESTRATOR_CONTEXT must be an error")
	}
	cfg.Current = "stale"
	t.Setenv("ORCHESTRATOR_CONTEXT", "")
	if n, err := pick("", "localhost:7946", false); n != "" || err != nil {
		t.Errorf("a stale current context must be ignored quietly: %q %v", n, err)
	}
}

func TestAContextNeverFallsBackToTheDefaultToken(t *testing.T) {
	home := isolate(t)
	dir := filepath.Join(home, ".config", "orchestrator")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("default-cluster-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveToken(); got != "default-cluster-token" {
		t.Fatalf("without a context the default file is used: %q", got)
	}
	activeContext, activeContextData = "prod", ctlContext{Server: "10.0.0.5:7946"} // signed out
	if got := resolveToken(); got != "" {
		t.Fatalf("a signed-out context sent another cluster's token: %q", got)
	}
	t.Setenv("ORCHESTRATOR_TOKEN", "explicit")
	if got := resolveToken(); got != "explicit" {
		t.Fatalf("an explicit environment token must win: %q", got)
	}
}
