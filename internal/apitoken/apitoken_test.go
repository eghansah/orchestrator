package apitoken

import (
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

var now = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func TestNewTokenVerifiesAndStoresOnlyAHash(t *testing.T) {
	rec, secret, err := New("laptop", types.TokenRoleAdmin, "alice", "u1", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Hash, secret) || strings.Contains(secret, rec.Hash) || len(rec.Hash) != 64 {
		t.Fatalf("record leaks or mangles the secret: %+v", rec)
	}
	tokens := map[string]types.APIToken{rec.ID: rec}
	users := map[string]types.User{"u1": {ID: "u1", Enabled: true}}
	if got, ok := Verify(tokens, users, secret, now); !ok || got.ID != rec.ID {
		t.Fatal("a fresh token must verify")
	}
	if id, ok := ID(secret); !ok || id != rec.ID {
		t.Fatalf("ID() = %q %v", id, ok)
	}
}

func TestVerifyRefusesBadTokens(t *testing.T) {
	rec, secret, _ := New("ci", types.TokenRoleReadOnly, "admin", "", time.Hour, now)
	tokens := map[string]types.APIToken{rec.ID: rec}
	flipped := secret[:len(secret)-1] + map[bool]string{true: "0", false: "1"}[secret[len(secret)-1] != '0']
	for name, tc := range map[string]struct {
		token string
		at    time.Time
	}{
		"wrong secret": {flipped, now},
		"expired":      {secret, now.Add(time.Hour)},
		"unknown id":   {"orct_" + strings.Repeat("0", 16) + "." + strings.Repeat("0", 64), now},
		"no prefix":    {strings.TrimPrefix(secret, "orct_"), now},
		"empty":        {"", now},
		"static admin": {"some-shared-admin-token", now},
	} {
		if _, ok := Verify(tokens, nil, tc.token, tc.at); ok {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestVerifyFollowsTheOwner(t *testing.T) {
	rec, secret, _ := New("laptop", types.TokenRoleAdmin, "alice", "u1", 0, now)
	tokens := map[string]types.APIToken{rec.ID: rec}
	if !rec.ExpiresAt.IsZero() {
		t.Fatal("ttl 0 must not expire")
	}
	if _, ok := Verify(tokens, map[string]types.User{"u1": {ID: "u1", Enabled: false}}, secret, now); ok {
		t.Error("a disabled owner's token still works")
	}
	if _, ok := Verify(tokens, map[string]types.User{}, secret, now); ok {
		t.Error("a deleted owner's token still works")
	}
	if _, ok := Verify(tokens, map[string]types.User{"u1": {ID: "u1", Enabled: true}}, secret, now.AddDate(5, 0, 0)); !ok {
		t.Error("a token without expiry stopped working")
	}
	bootstrap, bsecret, _ := New("boot", types.TokenRoleAdmin, "admin", "", 0, now)
	if _, ok := Verify(map[string]types.APIToken{bootstrap.ID: bootstrap}, nil, bsecret, now); !ok {
		t.Error("a token owned by no stored user must work")
	}
}

func TestNewValidatesInput(t *testing.T) {
	if _, _, err := New("", types.TokenRoleAdmin, "a", "", 0, now); err == nil {
		t.Error("empty name accepted")
	}
	if _, _, err := New("x\ny", types.TokenRoleAdmin, "a", "", 0, now); err == nil {
		t.Error("control character accepted")
	}
	if _, _, err := New("x", "root", "a", "", 0, now); err == nil {
		t.Error("unknown role accepted")
	}
	if _, _, err := New("x", types.TokenRoleAdmin, "a", "", -time.Hour, now); err == nil {
		t.Error("negative expiry accepted")
	}
	if _, _, err := New("x", types.TokenRoleAdmin, "a", "", MaxLifetime+time.Hour, now); err == nil {
		t.Error("excessive expiry accepted")
	}
}
