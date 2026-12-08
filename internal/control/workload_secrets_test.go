package control

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// Until placement delivers the files, accepting a declaration would start the
// workload without its secrets.
func TestSubmitRefusesDeclaredSecrets(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("worker")
	declared := []*gen.ServiceSecret{{Name: "A"}}

	_, errContainer := c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{
		Spec: &gen.ContainerSpec{Name: "web", Image: "nginx", Secrets: declared}})
	_, errStack := c.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{
		Spec: &gen.ComposeStackSpec{Name: "shop", ComposeYaml: "services: {}", Secrets: declared}})

	for _, err := range []error{errContainer, errStack} {
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("err = %v, want Unimplemented", err)
		}
	}
	if len(c.peer.State().Workloads) != 0 || len(node.placements()) != 0 {
		t.Error("a refused workload was stored or placed")
	}
}
