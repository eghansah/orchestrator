package raft

import (
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestIngressTLSPolicyState(t *testing.T) {
	f := newFSM()
	policy := types.DefaultIngressTLSPolicy()
	policy.MinVersion = "TLSv1.3"
	if res := applyCmd(t, f, cmdSetIngressTLSPolicy, policy); res != nil {
		t.Fatalf("apply policy: %v", res)
	}
	snap := f.State()
	if snap.IngressTLSPolicy == nil || *snap.IngressTLSPolicy != policy {
		t.Fatalf("policy not persisted: %+v", snap.IngressTLSPolicy)
	}
	policy.MinVersion = "TLSv1.2"
	if res := applyCmd(t, f, cmdSetIngressTLSPolicy, policy); res != nil {
		t.Fatalf("update policy: %v", res)
	}
	if snap.IngressTLSPolicy.MinVersion != "TLSv1.3" {
		t.Fatal("earlier state snapshot changed")
	}
}
