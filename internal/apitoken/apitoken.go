// Package apitoken creates and checks revocable API tokens. A token looks like
// "orct_<id>.<secret>": the ID finds the stored record, and only a SHA-256 hash
// of the 256-bit secret is kept, so a copy of the cluster state does not yield
// a usable token.
package apitoken

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	prefix = "orct_"
	// MaxNameLength bounds the display name.
	MaxNameLength = 64
	// MaxTokens bounds how many tokens the cluster stores.
	MaxTokens = 500
	// MaxLifetime is the longest expiry that can be requested.
	MaxLifetime = 10 * 365 * 24 * time.Hour
)

// ValidRole reports whether role is one a token can have.
func ValidRole(role string) bool {
	return role == types.TokenRoleAdmin || role == types.TokenRoleReadOnly
}

// ValidateName accepts a short printable name.
func ValidateName(name string) error {
	if name == "" || len(name) > MaxNameLength {
		return fmt.Errorf("token name must be 1 to %d characters", MaxNameLength)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("token name must not contain control characters")
		}
	}
	return nil
}

func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// New makes a token record and the secret string to give to its owner once.
// A zero ttl means the token does not expire.
func New(name, role, owner, ownerID string, ttl time.Duration, now time.Time) (types.APIToken, string, error) {
	if err := ValidateName(name); err != nil {
		return types.APIToken{}, "", err
	}
	if !ValidRole(role) {
		return types.APIToken{}, "", fmt.Errorf("role must be %q or %q", types.TokenRoleAdmin, types.TokenRoleReadOnly)
	}
	if ttl < 0 || ttl > MaxLifetime {
		return types.APIToken{}, "", fmt.Errorf("expiry must be between 0 (never) and 10 years")
	}
	id, err := randomHex(8)
	if err != nil {
		return types.APIToken{}, "", err
	}
	secret, err := randomHex(32)
	if err != nil {
		return types.APIToken{}, "", err
	}
	t := types.APIToken{ID: id, Name: name, Role: role, Owner: owner, OwnerID: ownerID, Hash: hash(secret), CreatedAt: now}
	if ttl > 0 {
		t.ExpiresAt = now.Add(ttl)
	}
	return t, prefix + id + "." + secret, nil
}

// ID extracts the record ID from a token string without checking it.
func ID(token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, prefix)
	if !ok {
		return "", false
	}
	id, secret, ok := strings.Cut(rest, ".")
	if !ok || len(id) != 16 || len(secret) != 64 {
		return "", false
	}
	return id, true
}

// Verify returns the token's record when presented is a current token: known,
// unexpired, with a matching secret, and owned by a user who still exists and
// is enabled (or by no user at all). The comparison of secrets takes constant
// time.
func Verify(tokens map[string]types.APIToken, users map[string]types.User, presented string, now time.Time) (types.APIToken, bool) {
	id, ok := ID(presented)
	if !ok {
		return types.APIToken{}, false
	}
	t, found := tokens[id]
	if !found {
		return types.APIToken{}, false
	}
	_, secret, _ := strings.Cut(presented, ".")
	if subtle.ConstantTimeCompare([]byte(hash(secret)), []byte(t.Hash)) != 1 {
		return types.APIToken{}, false
	}
	if !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt) {
		return types.APIToken{}, false
	}
	if t.OwnerID != "" {
		if u, ok := users[t.OwnerID]; !ok || !u.Enabled {
			return types.APIToken{}, false
		}
	}
	return t, true
}
