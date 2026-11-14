package raft

import (
	"encoding/json"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/pkg/types"
)

func applyCmd(t *testing.T, f *fsm, typ cmdType, payload any) any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	cmdData, err := json.Marshal(command{Type: typ, Data: data})
	if err != nil {
		t.Fatalf("marshal command: %v", err)
	}
	return f.Apply(&raft.Log{Data: cmdData})
}

func TestServiceNameUniqueAcrossServices(t *testing.T) {
	f := newFSM()

	if res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s1", Name: "api", ContainerFQDN: "app", ContainerPort: 80}); res != nil {
		t.Fatalf("first service create: %v", res)
	}
	res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s2", Name: "api", ContainerFQDN: "app2", ContainerPort: 81})
	if res == nil {
		t.Fatal("expected error creating second service with duplicate name, got nil")
	}
}

func TestServiceNameUniqueCaseInsensitive(t *testing.T) {
	f := newFSM()

	if res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s1", Name: "API", ContainerFQDN: "app", ContainerPort: 80}); res != nil {
		t.Fatalf("first service create: %v", res)
	}
	res := applyCmd(t, f, cmdApplyIngress, types.IngressRule{ID: "r1", Name: "api", ContainerFQDN: "app2", ContainerPort: 81})
	if res == nil {
		t.Fatal("expected error creating ingress rule with name colliding case-insensitively with an existing service, got nil")
	}
}

func TestIngressNameCollidesWithService(t *testing.T) {
	f := newFSM()

	if res := applyCmd(t, f, cmdApplyIngress, types.IngressRule{ID: "r1", Name: "web", ContainerFQDN: "app", ContainerPort: 80}); res != nil {
		t.Fatalf("first ingress create: %v", res)
	}
	res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s1", Name: "web", ContainerFQDN: "app2", ContainerPort: 81})
	if res == nil {
		t.Fatal("expected error creating service with name colliding with an existing ingress rule, got nil")
	}
}

func TestServiceNameUpdateSameIDAllowed(t *testing.T) {
	f := newFSM()

	if res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s1", Name: "api", ContainerFQDN: "app", ContainerPort: 80}); res != nil {
		t.Fatalf("first service create: %v", res)
	}
	// Re-applying the same ID (an update) with the same name must not collide with itself.
	res := applyCmd(t, f, cmdApplyService, types.Service{ID: "s1", Name: "api", ContainerFQDN: "app-renamed", ContainerPort: 8080})
	if res != nil {
		t.Fatalf("expected update of same service to succeed, got: %v", res)
	}
}

func TestIngressUnnamedRulesDoNotCollide(t *testing.T) {
	f := newFSM()

	if res := applyCmd(t, f, cmdApplyIngress, types.IngressRule{ID: "r1", ContainerFQDN: "app", ContainerPort: 80}); res != nil {
		t.Fatalf("first ingress create: %v", res)
	}
	res := applyCmd(t, f, cmdApplyIngress, types.IngressRule{ID: "r2", ContainerFQDN: "app2", ContainerPort: 81})
	if res != nil {
		t.Fatalf("expected two unnamed ingress rules to coexist, got: %v", res)
	}
}

func TestIngressRejectsExcessiveResponseTimeout(t *testing.T) {
	f := newFSM()
	res := applyCmd(t, f, cmdApplyIngress, types.IngressRule{
		ID: "slow", ContainerFQDN: "app", ContainerPort: 80, ResponseTimeoutSeconds: 86401,
	})
	if res == nil {
		t.Fatal("expected excessive response timeout to be rejected")
	}
	if len(f.state.IngressRules) != 0 {
		t.Fatal("invalid ingress rule was committed")
	}
}
