package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/apitoken"

	"github.com/eghansah/orchestrator/pkg/types"
)

const testAdmin = "shared-admin-token-for-tests"

// asToken sends a request to a handler behind the real auth middleware.
func asToken(t *testing.T, s *Server, token string, h http.HandlerFunc, id, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.SetPathValue("id", id)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.auth(h).ServeHTTP(w, req)
	return w
}

func mintToken(t *testing.T, s *Server, auth, body string) (id, secret string) {
	t.Helper()
	w := asToken(t, s, auth, s.handleCreateToken, "", body)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var out struct{ ID, Token string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.ID == "" || !strings.HasPrefix(out.Token, "orct_") {
		t.Fatalf("response: %s", w.Body)
	}
	return out.ID, out.Token
}

func TestAPITokenLifecycle(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = testAdmin

	if w := asToken(t, s, "", s.handleListTokens, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous list: %d", w.Code)
	}
	id, secret := mintToken(t, s, testAdmin, `{"name":"laptop","expires_days":30}`)

	// The new token works for the web API, and is marked as the current one.
	w := asToken(t, s, secret, s.handleListTokens, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list with the new token: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, leak := range []string{secret, "hash", `"token"`} {
		if strings.Contains(body, leak) {
			t.Errorf("list exposes %q: %s", leak, body)
		}
	}
	var list []tokenJSON
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list) != 1 || list[0].ID != id || !list[0].Current || list[0].Role != "admin" || list[0].ExpiresAt == 0 || list[0].Owner != "admin token" {
		t.Fatalf("list = %+v", list)
	}

	// Revoking it, even with itself, takes effect at once.
	if w := asToken(t, s, secret, s.handleRevokeToken, id, ""); w.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := asToken(t, s, secret, s.handleListTokens, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %d", w.Code)
	}
	if w := asToken(t, s, testAdmin, s.handleRevokeToken, id, ""); w.Code != http.StatusNotFound {
		t.Fatalf("revoking twice: %d", w.Code)
	}
}

func TestReadOnlyTokenIsRefusedByTheWebAPI(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = testAdmin
	_, secret := mintToken(t, s, testAdmin, `{"name":"viewer","role":"readonly"}`)
	if w := asToken(t, s, secret, s.handleListTokens, "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("read-only token on the web API: %d", w.Code)
	}
}

func TestCreateTokenValidatesRequests(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = testAdmin
	for name, body := range map[string]string{
		"no name":   `{"role":"admin"}`,
		"bad role":  `{"name":"x","role":"root"}`,
		"negative":  `{"name":"x","expires_days":-1}`,
		"too long":  `{"name":"x","expires_days":99999}`,
		"not json":  `nope`,
		"control":   `{"name":"a\u0000b"}`,
		"long name": `{"name":"` + strings.Repeat("a", 65) + `"}`,
	} {
		if w := asToken(t, s, testAdmin, s.handleCreateToken, "", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if n := len(s.peer.State().APITokens); n != 0 {
		t.Fatalf("%d tokens stored from refused requests", n)
	}
}

func TestTokenStopsWorkingWhenItsOwnerIsDisabled(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = testAdmin
	if _, err := s.peer.UpdateNodeProtocol("n1", types.ProtocolVersion); err != nil {
		t.Fatal(err)
	}
	u := types.User{ID: "u1", Username: "alice", Enabled: true}
	if err := s.peer.ApplyUser(u); err != nil {
		t.Fatal(err)
	}
	// A token made by that user's session.
	rec, secret := types.APIToken{}, ""
	{
		var err error
		rec, secret, err = newOwnedToken("alice", "u1")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.peer.ApplyAPIToken(rec); err != nil {
			t.Fatal(err)
		}
	}
	if w := asToken(t, s, secret, s.handleListTokens, "", ""); w.Code != http.StatusOK {
		t.Fatalf("owner enabled: %d", w.Code)
	}
	u.Enabled = false
	if err := s.peer.ApplyUser(u); err != nil {
		t.Fatal(err)
	}
	if w := asToken(t, s, secret, s.handleListTokens, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("token of a disabled user still works: %d", w.Code)
	}
}

func newOwnedToken(owner, ownerID string) (types.APIToken, string, error) {
	return apitoken.New("by "+owner, types.TokenRoleAdmin, owner, ownerID, 0, time.Now())
}
