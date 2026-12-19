package webui

import (
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// CIDRsOverlap itself is tested in internal/nettroubleshoot, which now owns
// it; this file only covers checkMeshCIDROverlap's own empty/invalid-input
// handling.

func TestCheckMeshCIDROverlap_EmptyOrInvalid(t *testing.T) {
	if got := checkMeshCIDROverlap(""); got != nil {
		t.Errorf("expected nil for empty CIDR, got %v", got)
	}
	if got := checkMeshCIDROverlap("not-a-cidr"); got != nil {
		t.Errorf("expected nil for invalid CIDR, got %v", got)
	}
}

func TestMeshWarningsOnlyForNodesInTheMesh(t *testing.T) {
	st := raft.ClusterState{Nodes: map[string]types.Node{
		"meshed": {ID: "meshed", MeshSubnet: "172.29.0.0/24"},
		"plain":  {ID: "plain"},
	}}
	for id, want := range map[string]bool{"meshed": true, "plain": false, "unknown": false} {
		if got := meshOnThisNode(st, id); got != want {
			t.Errorf("%s: meshOnThisNode = %v, want %v", id, got, want)
		}
	}
}

func TestMeshWarningNamesTheNetworkAndTheFix(t *testing.T) {
	// Every address on this machine is somewhere inside 0.0.0.0/1 or 128.0.0.0/1,
	// so a range covering them all is certain to overlap something real.
	var warnings []string
	for _, cidr := range []string{"0.0.0.0/1", "128.0.0.0/1"} {
		warnings = append(warnings, checkMeshCIDROverlap(cidr)...)
	}
	if len(warnings) == 0 {
		t.Skip("this machine has no IPv4 networks to overlap")
	}
	for _, want := range []string{"overlaps the cluster's mesh range", "ctl mesh set-cidr", "mesh tunnel"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning lacks %q:\n%s", want, warnings[0])
		}
	}
}
