package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestSessionsEndWhenUserIsDisabledOrDeleted(t *testing.T) {
	s := newTestServer(t)
	s.sessions = map[string]session{}
	apply := func(u types.User) {
		t.Helper()
		if err := s.peer.ApplyUser(u); err != nil {
			t.Fatal(err)
		}
	}
	call := func(h http.HandlerFunc, id string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/", nil)
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("handler: %d %s", w.Code, w.Body)
		}
	}
	u := types.User{ID: "u1", Username: "ada", Enabled: true, CreatedAt: time.Now()}
	apply(u)

	// Disabled elsewhere (another node's console): caught on the next request.
	token := s.newSession(u.ID)
	if !s.isValidSession(token) {
		t.Fatal("fresh session refused")
	}
	u.Enabled = false
	apply(u)
	if s.isValidSession(token) {
		t.Fatal("disabled user's session still valid")
	}

	// Toggled off and straight back on: the old session stays dead.
	u.Enabled = true
	apply(u)
	token = s.newSession(u.ID)
	call(s.handleToggleUser, u.ID)
	call(s.handleToggleUser, u.ID)
	if s.isValidSession(token) {
		t.Fatal("session revived by re-enabling")
	}

	token = s.newSession(u.ID)
	call(s.handleResetUserMFA, u.ID)
	if s.isValidSession(token) {
		t.Fatal("session survived an MFA reset")
	}

	token = s.newSession(u.ID)
	other := s.newSession("")
	call(s.handleDeleteUser, u.ID)
	if s.isValidSession(token) {
		t.Fatal("deleted user's session still valid")
	}
	if !s.isValidSession(other) {
		t.Fatal("bootstrap admin session was ended")
	}
}

func TestImportRefusesUnsafeNames(t *testing.T) {
	s := newTestServer(t)
	report := s.applyBundle(context.Background(), &export.Bundle{
		Secrets: []export.SecretEntry{
			{Name: "../up", BaoPath: "orchestrator/up"},
			{Name: "fine", BaoPath: "orchestrator/../../sys/policy"},
		},
		ConfigValues: []export.ConfigEntry{{Name: "a/b", Value: "v"}},
	}, false)
	if len(report.Errors) != 3 {
		t.Errorf("errors = %v, want 3", report.Errors)
	}
	state := s.peer.State()
	if len(state.Secrets) != 0 || len(state.ConfigValues) != 0 {
		t.Errorf("unsafe entries were stored: %v %v", state.Secrets, state.ConfigValues)
	}
}
