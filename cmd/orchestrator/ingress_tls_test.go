package main

import (
	"testing"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestIngressStateHashChangesWithTLSPolicy(t *testing.T) {
	state := internraft.ClusterState{}
	base := ingressStateHash(state)
	policy := types.DefaultIngressTLSPolicy()
	state.IngressTLSPolicy = &policy
	if ingressStateHash(state) == base {
		t.Fatal("storing TLS policy did not trigger ingress config rewrite")
	}
	base = ingressStateHash(state)
	policy.MinVersion = "TLSv1.3"
	if ingressStateHash(state) == base {
		t.Fatal("TLS policy edit did not trigger ingress config rewrite")
	}
}
