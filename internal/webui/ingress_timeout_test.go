package webui

import (
	"encoding/json"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestIngressResponseTimeoutAPI(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	if err := s.peer.ApplyDomain(types.Domain{ID: "domain-1", Name: "slow.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.peer.ApplyWorkload(types.Workload{
		ID: "workload-1", Container: &types.ContainerSpec{Name: "app"},
		PortAllocations: []types.PortAllocation{{ContainerPort: 8080, AllocatedPort: 45000}},
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"domain_id":"domain-1","path_prefix":"/","container_fqdn":"app","container_port":8080,"response_timeout_seconds":120}`
	created := call(t, s, "POST", "/api/ingress", body)
	if created.Code != 200 {
		t.Fatalf("create ingress: %d %s", created.Code, created.Body)
	}
	var result struct {
		RuleID string `json:"rule_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if got := s.peer.State().IngressRules[result.RuleID].ResponseTimeoutSeconds; got != 120 {
		t.Fatalf("stored timeout = %d, want 120", got)
	}

	updated := call(t, s, "POST", "/api/ingress/"+result.RuleID+"/update",
		`{"domain_id":"domain-1","path_prefix":"/","container_fqdn":"app","container_port":8080,"response_timeout_seconds":300}`)
	if updated.Code != 200 {
		t.Fatalf("update ingress: %d %s", updated.Code, updated.Body)
	}
	if got := s.peer.State().IngressRules[result.RuleID].ResponseTimeoutSeconds; got != 300 {
		t.Fatalf("updated timeout = %d, want 300", got)
	}

	listed := call(t, s, "GET", "/api/ingress", "")
	var rules []ingressRuleJSON
	if listed.Code != 200 || json.Unmarshal(listed.Body.Bytes(), &rules) != nil || len(rules) != 1 || rules[0].ResponseTimeoutSeconds != 300 {
		t.Fatalf("list ingress: %d %s", listed.Code, listed.Body)
	}

	invalid := call(t, s, "POST", "/api/ingress/"+result.RuleID+"/update",
		`{"domain_id":"domain-1","container_fqdn":"app","container_port":8080,"response_timeout_seconds":86401}`)
	if invalid.Code != 400 {
		t.Fatalf("invalid timeout: %d %s", invalid.Code, invalid.Body)
	}
}
