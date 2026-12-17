package agent

import "testing"

func TestAdmitRevision(t *testing.T) {
	a := &Agent{}
	for _, step := range []struct {
		revision uint64
		admitted bool
	}{{10, true}, {10, true}, {12, true}, {11, false}, {0, true}, {13, true}} {
		if got := a.admitRevision("w", step.revision) == ""; got != step.admitted {
			t.Errorf("revision %d admitted = %v, want %v", step.revision, got, step.admitted)
		}
	}
}
