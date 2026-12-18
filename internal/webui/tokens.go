package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/eghansah/orchestrator/internal/apitoken"
	"github.com/eghansah/orchestrator/pkg/types"
)

// caller says who made an authenticated web API request.
type caller struct {
	name    string // display name
	userID  string // stored user's ID; empty for the bootstrap admin and the shared admin token
	tokenID string // set when the request used an API token
}

type callerKey struct{}

func callerFrom(ctx context.Context) caller {
	c, _ := ctx.Value(callerKey{}).(caller)
	return c
}

// sessionCaller names the owner of a login session.
func (s *Server) sessionCaller(token string) caller {
	s.sessionsMu.RLock()
	sess := s.sessions[token]
	s.sessionsMu.RUnlock()
	if sess.userID == "" {
		return caller{name: "admin"}
	}
	if u, ok := s.peer.State().Users[sess.userID]; ok {
		return caller{name: u.Username, userID: u.ID}
	}
	return caller{name: "unknown user", userID: sess.userID}
}

// tokenJSON describes a token without its hash or secret.
type tokenJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Owner     string `json:"owner"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Current   bool   `json:"current,omitempty"` // the token that made this request
}

func tokenToJSON(t types.APIToken) tokenJSON {
	out := tokenJSON{ID: t.ID, Name: t.Name, Role: t.Role, Owner: t.Owner, CreatedAt: t.CreatedAt.Unix()}
	if !t.ExpiresAt.IsZero() {
		out.ExpiresAt = t.ExpiresAt.Unix()
	}
	return out
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	me := callerFrom(r.Context())
	now := time.Now()
	out := []tokenJSON{}
	for _, t := range s.peer.State().APITokens {
		if !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt) {
			continue // expired tokens no longer work; they are not worth listing
		}
		j := tokenToJSON(t)
		j.Current = me.tokenID != "" && me.tokenID == t.ID
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, out)
}

// handleCreateToken issues a token. Its secret is in this response only.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Role        string `json:"role"`
		ExpiresDays int    `json:"expires_days"` // 0 = never
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Role == "" {
		req.Role = types.TokenRoleAdmin
	}
	if req.ExpiresDays < 0 {
		writeError(w, http.StatusBadRequest, "expires_days cannot be negative")
		return
	}
	if len(s.peer.State().APITokens) >= apitoken.MaxTokens {
		writeError(w, http.StatusConflict, "too many tokens; revoke some first")
		return
	}
	me := callerFrom(r.Context())
	rec, secret, err := apitoken.New(req.Name, req.Role, me.name, me.userID,
		time.Duration(req.ExpiresDays)*24*time.Hour, time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.peer.ApplyAPIToken(rec); err != nil {
		writeError(w, raftHTTPStatus(err), "save token: "+err.Error())
		return
	}
	writeJSON(w, struct {
		tokenJSON
		Token string `json:"token"`
	}{tokenToJSON(rec), secret})
}

// handleRevokeToken removes a token. Any administrator may revoke any token,
// including the one making the request (that is how ctl logout works).
func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.peer.State().APITokens[id]; !ok {
		writeError(w, http.StatusNotFound, "token not found")
		return
	}
	if err := s.peer.RemoveAPIToken(id); err != nil {
		writeError(w, raftHTTPStatus(err), "revoke token: "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"revoked": true})
}
