package export

import (
	"testing"

	"gopkg.in/yaml.v3"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestFromStateOmitsReplicaChildren(t *testing.T) {
	state := internraft.ClusterState{Workloads: map[string]types.Workload{
		"parent": {ID: "parent", Container: &types.ContainerSpec{Name: "web", Replicas: 2}},
		"child":  {ID: "child", GroupName: "web", Container: &types.ContainerSpec{Name: "web-0"}},
	}}

	bundle := FromState(state)
	if len(bundle.Workloads) != 1 {
		t.Fatalf("exported workloads = %d, want 1", len(bundle.Workloads))
	}
	if bundle.Workloads[0].Container == nil || bundle.Workloads[0].Container.Name != "web" {
		t.Fatalf("exported workload = %#v, want parent workload", bundle.Workloads[0])
	}
}

func TestIngressResponseTimeoutExportRoundTrip(t *testing.T) {
	state := internraft.ClusterState{IngressRules: map[string]types.IngressRule{
		"slow": {ID: "slow", ResponseTimeoutSeconds: 120},
	}}
	bundle := FromState(state)
	if len(bundle.IngressRules) != 1 || bundle.IngressRules[0].ResponseTimeoutSeconds != 120 {
		t.Fatalf("exported ingress timeout = %+v", bundle.IngressRules)
	}
	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.IngressRules[0].ResponseTimeoutSeconds != 120 {
		t.Fatalf("imported ingress timeout = %d, want 120", decoded.IngressRules[0].ResponseTimeoutSeconds)
	}
}

func TestIngressTLSPolicyExportRoundTrip(t *testing.T) {
	policy := types.DefaultIngressTLSPolicy()
	policy.MinVersion = "TLSv1.3"
	state := internraft.ClusterState{IngressTLSPolicy: &policy}
	bundle := FromState(state)
	data, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.IngressTLSPolicy == nil || *decoded.IngressTLSPolicy != policy {
		t.Fatalf("TLS policy lost in export: %+v", decoded.IngressTLSPolicy)
	}
}

func TestManagedDomainExportRoundTrip(t *testing.T) {
	state := internraft.ClusterState{Domains: map[string]types.Domain{
		"domain-1": {ID: "domain-1", Name: "app.example.com", CertificateSource: "openbao", PKIMount: "pki", PKIRole: "ingress", CertTTLSeconds: 86400},
	}}
	bundle := FromState(state)
	data, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Domains) != 1 || decoded.Domains[0].CertificateSource != "openbao" || decoded.Domains[0].PKIRole != "ingress" || decoded.Domains[0].CertTTLSeconds != 86400 {
		t.Fatalf("managed domain settings lost in export: %+v", decoded.Domains)
	}
}

func TestUnmarshalRejectsInvalidWorkloadAndDuplicateNames(t *testing.T) {
	invalid := []byte("api_version: orchestrator/v1\nworkloads:\n  - kind: mystery\n")
	if _, err := Unmarshal(invalid); err == nil {
		t.Fatal("Unmarshal accepted an unknown workload kind")
	}

	duplicates := []byte("api_version: orchestrator/v1\nconfig_values:\n  - name: app\n    value: one\n  - name: app\n    value: two\n")
	if _, err := Unmarshal(duplicates); err == nil {
		t.Fatal("Unmarshal accepted duplicate config names")
	}
}
