package control

import (
	"context"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func submitStackYAML(c *cluster, name, composeYAML string) (*gen.SubmitResponse, error) {
	return c.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{
		Spec: &gen.ComposeStackSpec{Name: name, ComposeYaml: composeYAML},
	})
}

// A stack whose ports cannot be rewritten for a rootless node is refused up
// front, so nothing is persisted and nothing is retried.
func TestSubmitStackRefusesUnsupportedPorts(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n1")

	for name, yaml := range map[string]string{
		"range":    "services:\n  db:\n    image: postgres\n    ports: [\"5000-5010\"]\n",
		"variable": "services:\n  db:\n    image: postgres\n    ports: [\"${DB_PORT}:5432\"]\n",
	} {
		resp, err := submitStackYAML(c, "bad-"+name, yaml)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), `service "db"`) {
			t.Fatalf("%s: resp=%v err=%v, want InvalidArgument naming the service", name, resp, err)
		}
	}
	if n := len(c.peer.State().Workloads); n != 0 {
		t.Errorf("%d workloads persisted, want none", n)
	}
	if got := node.placements(); len(got) != 0 {
		t.Errorf("placed %v", got)
	}
}

// Inline ports get the same cluster-assigned binding as block ports, so a
// service created for the stack has an allocation to point at.
func TestSubmitStackAllocatesInlinePorts(t *testing.T) {
	c := newCluster(t)
	c.addNode("n1")

	resp, err := submitStackYAML(c, "pg", "services:\n  db:\n    image: postgres\n    ports: [\"5432\"]\n")
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	wl := c.peer.State().Workloads[resp.WorkloadId]
	if wl.Kind != types.KindStack || len(wl.PortAllocations) != 1 {
		t.Fatalf("allocations = %+v", wl.PortAllocations)
	}
	if pa := wl.PortAllocations[0]; pa.ContainerPort != 5432 || pa.AllocatedPort == 0 || pa.Protocol != "tcp" {
		t.Errorf("allocation = %+v", pa)
	}
}
