package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestReadPassword(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(f, []byte("tok-123\r\nsecond line ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readPassword(false, f); err != nil || got != "tok-123" {
		t.Errorf("file: %q %v", got, err)
	}
	if got, err := readPassword(false, ""); err != nil || got != "" {
		t.Errorf("none: %q %v", got, err)
	}
	if _, err := readPassword(true, f); err == nil {
		t.Error("both sources must be refused")
	}
	if _, err := readPassword(false, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing file must be an error")
	}
}

func TestSplitLeadingArg(t *testing.T) {
	name, rest := splitLeadingArg([]string{"ghcr", "--url", "x"})
	if name != "ghcr" || len(rest) != 2 {
		t.Errorf("got %q %v", name, rest)
	}
	name, rest = splitLeadingArg([]string{"--url", "x"})
	if name != "" || len(rest) != 2 {
		t.Errorf("got %q %v", name, rest)
	}
}

// registryConsole stands in for the web console's registry endpoints.
type registryConsole struct {
	mu    sync.Mutex
	posts map[string]map[string]string
}

func newRegistryConsole(t *testing.T) (*registryConsole, string) {
	t.Helper()
	rc := &registryConsole{posts: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[{"id":"r1","name":"ghcr","url":"https://ghcr.io","username":"me"}]`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := map[string]string{}
		_ = json.Unmarshal(raw, &body)
		rc.posts[r.URL.Path] = body
		_, _ = w.Write([]byte(`{"id":"r1","name":"ghcr","url":"https://ghcr.io","username":"me"}`))
	}))
	t.Cleanup(srv.Close)
	return rc, srv.URL
}

func TestRegistryAddSendsThePasswordFromAFile(t *testing.T) {
	rc, base := newRegistryConsole(t)
	pw := filepath.Join(t.TempDir(), "pw")
	_ = os.WriteFile(pw, []byte("tok-123\n"), 0o600)
	registryAddCmd(base, []string{"ghcr", "--url", "https://ghcr.io", "--username", "me", "--password-file", pw})
	got := rc.posts["/api/registries"]
	if got["name"] != "ghcr" || got["url"] != "https://ghcr.io" || got["username"] != "me" || got["password"] != "tok-123" {
		t.Errorf("posted %v", got)
	}
}

func TestRegistryUpdateKeepsTheUsernameUnlessChanged(t *testing.T) {
	rc, base := newRegistryConsole(t)
	pw := filepath.Join(t.TempDir(), "pw")
	_ = os.WriteFile(pw, []byte("new-token\n"), 0o600)
	registryUpdateCmd(base, []string{"ghcr", "--password-file", pw})
	got := rc.posts["/api/registries/r1/update"]
	// The server replaces the username on every update, so it must be sent back.
	if got["username"] != "me" || got["password"] != "new-token" {
		t.Errorf("posted %v", got)
	}
}

func TestRegistryRemoveByName(t *testing.T) {
	rc, base := newRegistryConsole(t)
	registryRemoveCmd(base, []string{"ghcr"})
	if _, ok := rc.posts["/api/registries/r1/delete"]; !ok {
		t.Errorf("no delete was sent: %v", rc.posts)
	}
}
