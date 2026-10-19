package main

import (
	"os"
	"path/filepath"
	"testing"
)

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
