package main

import (
	"os"
	"path/filepath"
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestIngressStateHashChangesWithResponseTimeout(t *testing.T) {
	state := internraft.ClusterState{IngressRules: map[string]types.IngressRule{
		"slow": {ID: "slow", Host: "slow.example.com", ResponseTimeoutSeconds: 0},
	}}
	before := ingressStateHash(state)
	rule := state.IngressRules["slow"]
	rule.ResponseTimeoutSeconds = 120
	state.IngressRules["slow"] = rule
	if got := ingressStateHash(state); got == before {
		t.Fatal("response timeout change did not trigger an ingress config rewrite")
	}
}

func TestIngressStateHashChangesWhenTwoRulesGetSameTimeout(t *testing.T) {
	state := internraft.ClusterState{IngressRules: map[string]types.IngressRule{
		"first":  {ID: "first", Host: "first.example.com"},
		"second": {ID: "second", Host: "second.example.com"},
	}}
	before := ingressStateHash(state)
	for id, rule := range state.IngressRules {
		rule.ResponseTimeoutSeconds = 120
		state.IngressRules[id] = rule
	}
	if got := ingressStateHash(state); got == before {
		t.Fatal("matching timeout updates to two rules did not trigger an ingress config rewrite")
	}
}

func TestResolveJoinTokenPersistsExplicitTokenOnJoiningNode(t *testing.T) {
	dataDir := t.TempDir()
	got := resolveJoinToken(dataDir, "join-secret", false)
	if got != "join-secret" {
		t.Fatalf("resolveJoinToken() = %q, want join-secret", got)
	}

	raw, err := os.ReadFile(filepath.Join(dataDir, "join-token"))
	if err != nil {
		t.Fatalf("read persisted join token: %v", err)
	}
	if string(raw) != "join-secret" {
		t.Fatalf("persisted join token = %q, want join-secret", raw)
	}
	if got := resolveJoinToken(dataDir, "", false); got != "join-secret" {
		t.Fatalf("resolveJoinToken() after restart = %q, want join-secret", got)
	}
}

func TestResolveAdminTokenPersistsExplicitTokenOnJoiningNode(t *testing.T) {
	dataDir := t.TempDir()
	got := resolveAdminToken(dataDir, "admin-secret", false)
	if got != "admin-secret" {
		t.Fatalf("resolveAdminToken() = %q, want admin-secret", got)
	}
	if got := resolveAdminToken(dataDir, "", false); got != "admin-secret" {
		t.Fatalf("resolveAdminToken() after restart = %q, want admin-secret", got)
	}
}

func TestResolveTokensDoNotCreateDataDirWithoutCredentials(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "missing")
	if got := resolveJoinToken(dataDir, "", false); got != "" {
		t.Fatalf("resolveJoinToken() = %q, want empty", got)
	}
	if got := resolveAdminToken(dataDir, "", false); got != "" {
		t.Fatalf("resolveAdminToken() = %q, want empty", got)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("token resolution created data directory: err=%v", err)
	}
}
