package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	dbV1 = "services:\n  db:\n    image: postgres:15\n    volumes:\n      - pgdata:/var/lib/postgresql/data\nvolumes:\n  pgdata: {}\n"
	dbV2 = "services:\n  db:\n    image: postgres:16\n    volumes:\n      - pgdata:/var/lib/postgresql/data\nvolumes:\n  pgdata: {}\n"
)

func stackReq(name, yaml string, update bool) *gen.SubmitStackRequest {
	return &gen.SubmitStackRequest{Update: update, Spec: &gen.ComposeStackSpec{Name: name, ComposeYaml: yaml}}
}

// updateCluster runs stack "db" on node b, though a is emptier and sorts first,
// with a service endpoint that targets it.
func updateCluster(t *testing.T) (c *cluster, a, b *fakeNode, id string) {
	t.Helper()
	c = newCluster(t)
	a, b = c.addNode("a"), c.addNode("b")
	c.upgraded()
	wl := types.Workload{ID: "w", Kind: types.KindStack, NodeID: "b", Phase: types.PhaseRunning,
		Stack: &types.ComposeStackSpec{Name: "db", ComposeYAML: dbV1}}
	if _, err := c.peer.CreateWorkload(wl); err != nil {
		t.Fatal(err)
	}
	if err := c.peer.ApplyService(types.Service{ID: "svc1", Name: "pg", ContainerFQDN: "db", ContainerPort: 5432, SystemPort: 40001}); err != nil {
		t.Fatal(err)
	}
	return c, a, b, "w"
}

func TestUpdateStackReplacesDefinitionInPlace(t *testing.T) {
	c, a, b, id := updateCluster(t)
	before := c.peer.State().Workloads[id]

	resp, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, true))
	if err != nil || !resp.Accepted || resp.WorkloadId != id || resp.RolledBack {
		t.Fatalf("update: %v, %v", resp, err)
	}
	got := c.peer.State().Workloads[id]
	if got.Phase != types.PhaseRunning || got.NodeID != "b" || got.Stack.ComposeYAML != dbV2 || got.CreatedAt != before.CreatedAt {
		t.Fatalf("after update: phase %v node %s created %v yaml %q", got.Phase, got.NodeID, got.CreatedAt, got.Stack.ComposeYAML)
	}
	if len(c.peer.State().Workloads) != 1 {
		t.Fatalf("update left %d workloads", len(c.peer.State().Workloads))
	}
	// The node that has the volumes is the one that stops and starts it.
	if !slices.Equal(b.removed, []string{id}) || !slices.Equal(b.placements(), []string{id}) || len(a.placements())+len(a.removed) != 0 {
		t.Errorf("b removed %v placed %v; a placed %v removed %v", b.removed, b.placements(), a.placements(), a.removed)
	}
	// Anonymous volumes are not deleted as a side effect of editing a manifest.
	if keeps := b.removalKeeps(); !slices.Equal(keeps, []bool{true}) {
		t.Errorf("removal keep-volumes = %v, want [true]", keeps)
	}
	// The stable endpoint still points at the same name and port.
	svc := c.peer.State().Services["svc1"]
	if svc.ContainerFQDN != "db" || svc.ContainerPort != 5432 || svc.SystemPort != 40001 {
		t.Errorf("service changed: %+v", svc)
	}
}

func TestSubmitStackAgainNeedsUpdate(t *testing.T) {
	c, _, b, _ := updateCluster(t)
	_, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, false))
	if status.Code(err) != codes.AlreadyExists || !strings.Contains(err.Error(), "--update") {
		t.Fatalf("resubmit: %v", err)
	}
	if len(b.removed)+len(b.placements()) != 0 {
		t.Error("a refused resubmit touched the node")
	}
	_, err = c.ctrl.SubmitStack(context.Background(), stackReq("nope", dbV2, true))
	if status.Code(err) != codes.NotFound || !strings.Contains(err.Error(), "without --update") {
		t.Fatalf("update of a missing stack: %v", err)
	}
}

// A manifest that is wrong is refused before the running stack is touched.
func TestUpdateStackValidatesBeforeStopping(t *testing.T) {
	c, a, b, id := updateCluster(t)
	before := c.peer.State().Workloads[id]
	for name, yaml := range map[string]string{
		"not yaml":        "services: [",
		"no services":     "services: {}\n",
		"variable port":   "services:\n  db:\n    image: x\n    ports: [\"${PORT}:5432\"]\n",
		"container range": "services:\n  db:\n    image: x\n    ports: [\"8000-8010\"]\n",
	} {
		_, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", yaml, true))
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	got := c.peer.State().Workloads[id]
	if got.Revision != before.Revision || got.Stack.ComposeYAML != dbV1 || got.Phase != types.PhaseRunning {
		t.Errorf("a refused update changed the stored stack: %+v", got)
	}
	if len(b.removed)+len(b.placements())+len(a.removed)+len(a.placements()) != 0 {
		t.Error("a refused update stopped or started something")
	}
}

func TestUpdateStackRollsBackWhenNewDefinitionFailsToStart(t *testing.T) {
	c, _, b, id := updateCluster(t)
	b.rejectFn = func(wl *gen.Workload) string {
		if strings.Contains(wl.GetStack().GetComposeYaml(), "postgres:16") {
			return "pull postgres:16: manifest unknown"
		}
		return ""
	}
	resp, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, true))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Accepted || !resp.RolledBack || resp.WorkloadId != id {
		t.Fatalf("response = %+v", resp)
	}
	for _, want := range []string{"update failed", "pull postgres:16: manifest unknown", "rolled back to the previous definition"} {
		if !strings.Contains(resp.Reason, want) {
			t.Errorf("reason %q lacks %q", resp.Reason, want)
		}
	}
	got := c.peer.State().Workloads[id]
	if got.Stack.ComposeYAML != dbV1 || got.Phase != types.PhaseRunning || got.NodeID != "b" {
		t.Fatalf("after rollback: phase %v node %s yaml %q", got.Phase, got.NodeID, got.Stack.ComposeYAML)
	}
	if len(b.placements()) != 2 {
		t.Errorf("placements = %v, want the new definition and then the old", b.placements())
	}
	// The failed attempt is not left as the workload's error.
	if n := c.ctrl.placeNote(id); n.Reason != "" {
		t.Errorf("stale place error after a successful rollback: %q", n.Reason)
	}
}

func TestUpdateStackReportsWhenRollbackAlsoFails(t *testing.T) {
	c, _, b, id := updateCluster(t)
	b.reject = "no space left on device"
	resp, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, true))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Accepted || resp.RolledBack {
		t.Fatalf("response = %+v", resp)
	}
	if !strings.Contains(resp.Reason, "also failed") || !strings.Contains(resp.Reason, "no space left on device") {
		t.Errorf("reason = %q", resp.Reason)
	}
	// What the cluster keeps retrying is the previous definition.
	if got := c.peer.State().Workloads[id]; got.Stack.ComposeYAML != dbV1 || got.Phase != types.PhaseFailed {
		t.Errorf("phase %v yaml %q", got.Phase, got.Stack.ComposeYAML)
	}
}

func TestUpdateStackKeepsOldDefinitionWhenItCannotBeStopped(t *testing.T) {
	c, _, b, id := updateCluster(t)
	b.setFailRemove(true)
	resp, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, true))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Accepted || !resp.RolledBack || !strings.Contains(resp.Reason, "compose down: boom") || !strings.Contains(resp.Reason, "unchanged") {
		t.Fatalf("response = %+v", resp)
	}
	got := c.peer.State().Workloads[id]
	if got.Stack.ComposeYAML != dbV1 || got.Phase != types.PhaseRunning || len(b.placements()) != 0 {
		t.Errorf("phase %v yaml %q placements %v", got.Phase, got.Stack.ComposeYAML, b.placements())
	}
}

func TestUpdateStackRefusesWhenItsNodeIsGone(t *testing.T) {
	c, a, _, id := updateCluster(t)
	c.setNode(types.Node{ID: "b", Address: "127.0.0.1:1", Status: types.NodeUnreachable, ProtocolVersion: types.ProtocolVersion})
	_, err := c.ctrl.SubmitStack(context.Background(), stackReq("db", dbV2, true))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `node "b" is not available`) {
		t.Fatalf("err = %v", err)
	}
	if c.peer.State().Workloads[id].Stack.ComposeYAML != dbV1 || len(a.placements()) != 0 {
		t.Error("the stack moved or changed without its volumes")
	}
}

// The secrets belong to the stack's name and service, so an update neither
// deletes them from OpenBao nor mints a different identity.
func TestUpdateStackKeepsItsSecrets(t *testing.T) {
	c := newCluster(t)
	ev := &events{}
	node := c.secretsWorker(ev)
	c.useFakeOpenBao(ev)
	submit := func(yaml string, update bool) *gen.SubmitResponse {
		t.Helper()
		resp, err := c.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{Update: update, Spec: &gen.ComposeStackSpec{
			Name: "shop", ComposeYaml: yaml,
			Secrets: []*gen.ServiceSecret{{Service: "api", Name: "KEY"}},
		}})
		if err != nil || !resp.Accepted {
			t.Fatalf("submit (update=%v): %v %v", update, resp, err)
		}
		return resp
	}
	first := submit("services:\n  api: {image: a}\n", false)
	firstLogin := node.fetch.Logins[0]
	second := submit("services:\n  api: {image: a:2}\n", true)

	// An update that does not repeat the declarations keeps them.
	bare, err := c.ctrl.SubmitStack(context.Background(), stackReq("shop", "services:\n  api: {image: a:3}\n", true))
	if err != nil || !bare.Accepted {
		t.Fatalf("update without declarations: %v %v", bare, err)
	}
	if wl := c.peer.State().Workloads[first.WorkloadId]; len(wl.Stack.Secrets) != 1 || wl.Stack.Secrets[0].Name != "KEY" || !strings.Contains(wl.Stack.ComposeYAML, "a:3") {
		t.Fatalf("declarations lost on a bare update: %+v", wl.Stack)
	}
	if len(node.fetch.Logins) != 1 || node.fetch.Logins[0].Identity != "shop.api" {
		t.Fatalf("bare update did not deliver the secret: %v", node.fetch.Logins)
	}

	if second.WorkloadId != first.WorkloadId {
		t.Fatalf("update created workload %s, want %s", second.WorkloadId, first.WorkloadId)
	}
	login := node.fetch.Logins[0]
	if login.Identity != "shop.api" || login.Identity != firstLogin.Identity {
		t.Errorf("identity %q after update, %q before", login.Identity, firstLogin.Identity)
	}
	for _, e := range ev.all() {
		if strings.HasPrefix(e, "delete") {
			t.Errorf("update deleted from OpenBao: %q in %v", e, ev.all())
		}
	}
	if _, held := c.peer.State().DeletedItems["shop"]; held {
		t.Error("update moved the stack to Deleted items")
	}
	if wl := c.peer.State().Workloads[first.WorkloadId]; len(wl.Stack.Secrets) != 1 || wl.Stack.Secrets[0].Name != "KEY" {
		t.Errorf("declared secrets after update: %+v", wl.Stack.Secrets)
	}
}
