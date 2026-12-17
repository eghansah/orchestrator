package raft

import (
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestUnsafeIngressNamesAreRejected(t *testing.T) {
	p, err := NewInmemPeer("n1")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown() //nolint:errcheck

	for name, err := range map[string]error{
		"rule host":   p.ApplyIngress(types.IngressRule{ID: "r1", Host: "a.com\nx"}),
		"rule path":   p.ApplyIngress(types.IngressRule{ID: "r2", PathPrefix: "/a b"}),
		"domain name": p.ApplyDomain(types.Domain{ID: "d1", Name: "a b"}),
	} {
		if !IsRejected(err) {
			t.Errorf("%s: err = %v, want a rejection", name, err)
		}
	}
	if s := p.State(); len(s.IngressRules) != 0 || len(s.Domains) != 0 {
		t.Errorf("unsafe entries were stored: %v %v", s.IngressRules, s.Domains)
	}
}
