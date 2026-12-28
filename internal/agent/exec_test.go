package agent

import (
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestExecTarget(t *testing.T) {
	all := []types.ActualContainer{
		{Name: "s-web-1", WorkloadID: "s", ComposeService: "web"},
		{Name: "s-db-1", WorkloadID: "s", ComposeService: "db"},
		{Name: "ingressd"},
	}
	if got, err := execTarget(all, "s", "db"); err != nil || got != "s-db-1" {
		t.Fatal(got, err)
	}
	if _, err := execTarget(all, "s", ""); err == nil || !strings.Contains(err.Error(), "db, web") {
		t.Fatal(err)
	}
	if _, err := execTarget(all, "s", "ingressd"); err == nil {
		t.Fatal("reached a container of another workload")
	}
}
