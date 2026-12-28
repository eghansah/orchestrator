package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

func mtlsCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	for _, id := range []string{"n1", "n2"} {
		c.addNode(id)
		n := c.peer.State().Nodes[id]
		n.ProtocolVersion = types.ProtocolVersion
		c.setNode(n)
		if _, err := c.peer.UpdateNodeProtocol(id, types.ProtocolVersion); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func (c *cluster) running(id, name, node string) {
	c.t.Helper()
	if err := c.peer.ApplyWorkload(types.Workload{ID: id, Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: node,
		Container: &types.ContainerSpec{Name: name, Image: "i", Ports: []types.PortMapping{{ContainerPort: 9000}}}}); err != nil {
		c.t.Fatal(err)
	}
}

func setMTLS(c *cluster, req *gen.SetMTLSSettingsRequest) error {
	_, err := c.ctrl.SetMTLSSettings(context.Background(), req)
	return err
}

func ptr[T any](v T) *T { return &v }

func TestMTLSPolicyRules(t *testing.T) {
	c := mtlsCluster(t)
	c.running("a", "payments", "n1")

	// Callers would dial a replica that has no proxy with TLS.
	err := setMTLS(c, &gen.SetMTLSSettingsRequest{Mode: ptr("strict")})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "payments") {
		t.Fatalf("off to strict with an unprotected replica: %v", err)
	}
	if err := setMTLS(c, &gen.SetMTLSSettingsRequest{Mode: ptr("permissive")}); err != nil {
		t.Fatal(err)
	}
	if s := wlmtls.Settings(c.peer.State()); len(s.CAs) != 1 || !s.CAs[0].Signing {
		t.Fatalf("CAs = %+v", s.CAs)
	}
	ctx := WithActor(context.Background(), "alice")
	if _, err := c.ctrl.SetMTLSPolicy(ctx, &gen.SetMTLSPolicyRequest{Service: "payments", InboundOptOut: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	p := c.peer.State().MTLSPolicies["payments"]
	audit := c.peer.State().MTLSAudit
	if p.UpdatedBy != "alice" || p.UpdatedAt.IsZero() || audit[len(audit)-1].Service != "payments" || audit[len(audit)-1].Actor != "alice" {
		t.Fatalf("policy %+v audit %+v", p, audit)
	}
	if _, err := c.ctrl.SetMTLSPolicy(ctx, &gen.SetMTLSPolicyRequest{Service: "nobody"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown service: %v", err)
	}

	// Prohibition overrides the recorded opt-out and refuses new ones.
	if err := setMTLS(c, &gen.SetMTLSSettingsRequest{ProhibitOptOut: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if wlmtls.PolicyFor(c.peer.State(), "payments").OptedOut {
		t.Fatal("an opt-out stayed effective under prohibition")
	}
	if _, err := c.ctrl.SetMTLSPolicy(ctx, &gen.SetMTLSPolicyRequest{Service: "payments", InboundOptOut: ptr(true)}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("opt-out under prohibition: %v", err)
	}
	if err := setMTLS(c, &gen.SetMTLSSettingsRequest{Mode: ptr("off")}); err == nil {
		t.Fatal("mode was lowered under prohibition")
	}
	report, err := c.ctrl.GetMTLS(context.Background(), &gen.GetMTLSRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(report.String(), "PRIVATE KEY") {
		t.Fatal("the report carries a private key")
	}
}

func TestSignWorkloadCertBindsIdentityToTheAssignedNode(t *testing.T) {
	c := mtlsCluster(t)
	c.running("a", "payments", "n1")
	if err := setMTLS(c, &gen.SetMTLSSettingsRequest{Mode: ptr("permissive")}); err != nil {
		t.Fatal(err)
	}
	_, csr, err := wlmtls.NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	nodes := c.peer.State().Nodes
	resp, err := c.ctrl.SignWorkloadCert(nodes["n1"].TLSCert, &gen.SignWorkloadCertRequest{WorkloadId: "a", CsrPem: csr})
	if err != nil {
		t.Fatal(err)
	}
	info, _, err := wlmtls.Inspect([]byte(resp.CertPem))
	if err != nil || info.Identity != "payments" {
		t.Fatalf("identity %q %v", info.Identity, err)
	}
	for name, req := range map[string]struct {
		cert []byte
		req  *gen.SignWorkloadCertRequest
	}{
		"another node's replica": {nodes["n2"].TLSCert, &gen.SignWorkloadCertRequest{WorkloadId: "a", CsrPem: csr}},
		"an unregistered caller": {[]byte("x"), &gen.SignWorkloadCertRequest{WorkloadId: "a", CsrPem: csr}},
		"an unknown system name": {nodes["n1"].TLSCert, &gen.SignWorkloadCertRequest{System: "system:admin", CsrPem: csr}},
		"no identity at all":     {nodes["n1"].TLSCert, &gen.SignWorkloadCertRequest{CsrPem: csr}},
	} {
		if _, err := c.ctrl.SignWorkloadCert(req.cert, req.req); err == nil {
			t.Errorf("signed for %s", name)
		}
	}
}

type reported map[string]types.ActualWorkloadState

func (r reported) AllStates() map[string]types.ActualWorkloadState { return r }

func TestReconcilerReplacesAReplicaTheNodeAsksFor(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n1")
	c.running("a", "payments", "n1")
	c.rec.actual = reported{"n1": {NodeID: "n1", ReportedAt: time.Now(), Containers: []types.ActualContainer{
		{WorkloadID: "a", Name: "payments", State: types.StateRunning, Replace: true}}}}
	c.converge()
	if got := node.placements(); len(got) == 0 || got[0] != "a" {
		t.Fatalf("placements = %v, want the workload placed again in place", got)
	}
}
