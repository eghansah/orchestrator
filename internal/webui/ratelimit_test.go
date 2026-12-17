package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFailedLoginsAreLimited(t *testing.T) {
	s := newTestServer(t)
	s.webPassword = "right"
	s.sessions = map[string]session{}
	h := s.Handler()
	login := func(addr, user, password string) int {
		req := httptest.NewRequest("POST", "/api/auth/login",
			strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, user, password)))
		req.RemoteAddr = addr + ":1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("missing security headers: %v", w.Header())
		}
		return w.Code
	}

	// Successful logins do not use up the allowance.
	for range maxFailuresByUser * 2 {
		if code := login("10.0.0.1", "admin", "right"); code != http.StatusOK {
			t.Fatalf("good login = %d", code)
		}
	}
	for range maxFailuresByUser {
		if code := login("10.0.0.1", "admin", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("bad login = %d", code)
		}
	}
	if code := login("10.0.0.1", "ADMIN", "right"); code != http.StatusTooManyRequests {
		t.Fatalf("after the limit = %d, want 429", code)
	}
	if code := login("10.0.0.2", "admin", "right"); code != http.StatusOK {
		t.Fatalf("another address = %d, want 200", code)
	}
	// Spraying usernames from one address is bounded too.
	for i := range maxFailuresByAddr {
		login("10.0.0.3", fmt.Sprint("u", i), "wrong")
	}
	if code := login("10.0.0.3", "admin", "right"); code != http.StatusTooManyRequests {
		t.Fatalf("after spraying = %d, want 429", code)
	}
}

func TestAttemptLimiterWindowExpires(t *testing.T) {
	var l attemptLimiter
	now := time.Now()
	if !l.take("k", 1, now) || l.take("k", 1, now) {
		t.Fatal("limit of one not enforced")
	}
	if !l.take("k", 1, now.Add(loginWindow+time.Second)) {
		t.Fatal("limit did not reset")
	}
}
