package webui

import "testing"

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
