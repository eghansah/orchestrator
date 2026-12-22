package main

import (
	"slices"
	"testing"

	"github.com/eghansah/orchestrator/internal/proxycfg"
)

func TestResolveBackendsUsesEveryLocalReplica(t *testing.T) {
	e := proxycfg.Entry{NodeID: "n1", AllocatedPort: 30000, LocalPorts: []uint32{30000, 30001}, NodeDataIP: "10.0.0.1", SystemPort: 40000}
	if got := resolveBackends(e, "n1"); !slices.Equal(got, []string{"127.0.0.1:30000", "127.0.0.1:30001"}) {
		t.Errorf("local: %v", got)
	}
	// Another node sends to this node's proxyd, which does the sharing.
	if got := resolveBackends(e, "n2"); !slices.Equal(got, []string{"10.0.0.1:40000"}) {
		t.Errorf("remote: %v", got)
	}
}
