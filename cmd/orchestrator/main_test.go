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

func TestStateHashChangesWithProxyConfigInputs(t *testing.T) {
	newState := func() internraft.ClusterState {
		return internraft.ClusterState{
			Services:     map[string]types.Service{"s": {ID: "s", ContainerPort: 80}},
			IngressRules: map[string]types.IngressRule{"r": {ID: "r", ContainerPort: 80}},
			Workloads:    map[string]types.Workload{"w": {ID: "w"}},
			Nodes:        map[string]types.Node{"n": {ID: "n"}},
		}
	}
	changes := map[string]func(internraft.ClusterState){
		"service container port": func(s internraft.ClusterState) {
			svc := s.Services["s"]
			svc.ContainerPort = 8080
			s.Services["s"] = svc
		},
		"ingress container port": func(s internraft.ClusterState) {
			rule := s.IngressRules["r"]
			rule.ContainerPort = 8080
			s.IngressRules["r"] = rule
		},
		"ingress name": func(s internraft.ClusterState) {
			rule := s.IngressRules["r"]
			rule.Name = "web"
			s.IngressRules["r"] = rule
		},
		"workload phase": func(s internraft.ClusterState) {
			wl := s.Workloads["w"]
			wl.Phase = types.PhaseRunning
			s.Workloads["w"] = wl
		},
		"node status": func(s internraft.ClusterState) {
			n := s.Nodes["n"]
			n.Status = types.NodeDraining
			s.Nodes["n"] = n
		},
	}
	for name, change := range changes {
		state := newState()
		before := stateHash(state)
		change(state)
		if stateHash(state) == before {
			t.Errorf("%s change did not trigger a proxy config rewrite", name)
		}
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
