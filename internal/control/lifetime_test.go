package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	deleteOwn    = "delete secret/metadata/orchestrator-workloads/web/own"
	deleteShared = "delete secret/metadata/orchestrator-workloads/web/shared"
	deleteRole   = "delete auth/approle-workloads/role/web"
)

func lifetimeCluster(t *testing.T) (*cluster, *events) {
	c := newCluster(t)
	ev := &events{}
	c.secretsWorker(ev)
	c.useFakeOpenBao(ev)
	return c, ev
}

func setOwn(c *cluster) error {
	_, err := c.ctrl.SetWorkloadSecret(context.Background(), &gen.SetWorkloadSecretRequest{Workload: "web", Name: "own", Value: "v"})
	return err
}

// deployWeb sets web's own secret and submits it with that and a global one.
func deployWeb(c *cluster) string {
	c.t.Helper()
	if err := setOwn(c); err != nil {
		c.t.Fatal(err)
	}
	resp, err := submitWeb(c)
	if err != nil || !resp.Accepted {
		c.t.Fatalf("submit: %v %v", resp, err)
	}
	return resp.WorkloadId
}

func remove(c *cluster, id string) {
	c.t.Helper()
	resp, err := c.ctrl.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{WorkloadId: id})
	if err != nil || !resp.Accepted {
		c.t.Fatalf("remove: %v %v", resp, err)
	}
}

func deleteItem(c *cluster) time.Time {
	c.t.Helper()
	resp, err := c.ctrl.DeleteDeletedItem(context.Background(), &gen.DeleteDeletedItemRequest{Name: "web"})
	if err != nil {
		c.t.Fatal(err)
	}
	return time.Unix(resp.PurgeAt, 0)
}

func definition(id, name string) types.WorkloadTemplate {
	return types.WorkloadTemplate{ID: id, Name: name, Kind: types.KindContainer, Container: &types.ContainerSpec{Image: "nginx"}}
}

func TestRemovedWorkloadSecretsWaitInDeletedItems(t *testing.T) {
	c, ev := lifetimeCluster(t)
	remove(c, deployWeb(c))

	list, err := c.ctrl.ListDeletedItems(context.Background(), &gen.ListDeletedItemsRequest{})
	if err != nil || len(list.Items) != 1 || list.Items[0].Definition || list.Items[0].PurgeAt != 0 ||
		!slices.Equal(list.Items[0].Secrets, []string{"own"}) {
		t.Fatalf("items = %v %v", list, err)
	}
	// Nothing may take over the name and its secrets.
	if _, err := submitWeb(c); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("submit into held name: %v", err)
	}
	if err := setOwn(c); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("write into held name: %v", err)
	}
	// It stays until deleted from Deleted items, however long that is.
	c.ctrl.purgeDueItems(context.Background(), time.Now().Add(365*24*time.Hour))
	if len(c.peer.State().DeletedItems) != 1 || strings.Contains(strings.Join(ev.all(), "\n"), "delete ") {
		t.Fatalf("purged without being deleted: %v", ev.all())
	}

	if _, err := c.ctrl.RestoreDeletedItem(context.Background(), &gen.RestoreDeletedItemRequest{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if resp, err := submitWeb(c); err != nil || !resp.Accepted {
		t.Fatalf("submit after restore: %v %v", resp, err)
	}
}

func TestPurgeAfterThirtyDays(t *testing.T) {
	c, ev := lifetimeCluster(t)
	remove(c, deployWeb(c))
	due := deleteItem(c)
	if days := time.Until(due).Hours() / 24; days < 29.9 || days > 30 {
		t.Fatalf("purge in %.1f days", days)
	}
	if again := deleteItem(c); !again.Equal(due) {
		t.Errorf("deleting again moved the date: %v", again)
	}
	c.ctrl.purgeDueItems(context.Background(), due.Add(-time.Hour))
	if len(c.peer.State().DeletedItems) != 1 {
		t.Fatal("purged early")
	}
	c.ctrl.purgeDueItems(context.Background(), due.Add(time.Second))
	for _, want := range []string{deleteOwn, deleteShared, deleteRole} {
		if !slices.Contains(ev.all(), want) {
			t.Errorf("purge did not %s: %v", want, ev.all())
		}
	}
	state := c.peer.State()
	if len(state.DeletedItems) != 0 || len(state.SecretRecords) != 0 {
		t.Errorf("left %v %v", state.DeletedItems, state.SecretRecords)
	}
}

func TestDefinitionKeepsSecretsAndIsRestorable(t *testing.T) {
	c, ev := lifetimeCluster(t)
	if err := c.peer.ApplyTemplate(definition("t1", "web")); err != nil {
		t.Fatal(err)
	}
	id := deployWeb(c)
	if err := c.peer.ApplyTemplate(definition("t1", "renamed")); err == nil || !strings.Contains(err.Error(), "cannot rename") {
		t.Errorf("rename: %v", err)
	}
	remove(c, id)
	if len(c.peer.State().DeletedItems) != 0 {
		t.Fatal("secrets of a definition's workload were deleted with it")
	}

	// Deleted while deployed again: the workload keeps working, and the purge
	// waits for it to go.
	id = deployWeb(c)
	if err := c.peer.DeleteTemplate("t1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.peer.ApplyTemplate(definition("t2", "web")); err == nil {
		t.Error("a new definition took a deleted one's name")
	}
	if err := setOwn(c); err != nil {
		t.Errorf("rotating a deployed workload's secret: %v", err)
	}
	due := deleteItem(c)
	c.ctrl.purgeDueItems(context.Background(), due.Add(time.Hour))
	if len(c.peer.State().DeletedItems) != 1 || slices.Contains(ev.all(), deleteOwn) {
		t.Fatal("purged while deployed")
	}
	remove(c, id)

	if _, err := c.ctrl.RestoreDeletedItem(context.Background(), &gen.RestoreDeletedItemRequest{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if got := c.peer.State().Templates["t1"].Name; got != "web" {
		t.Errorf("restored definition = %q", got)
	}
}

func TestGlobalCopiesDoNotOutliveTheirDeclaration(t *testing.T) {
	c, ev := lifetimeCluster(t)
	id := deployWeb(c)
	remove(c, id)
	if _, err := c.ctrl.RestoreDeletedItem(context.Background(), &gen.RestoreDeletedItemRequest{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	resp, err := c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{
		Name: "web", Image: "nginx", Secrets: []*gen.ServiceSecret{{Name: "own"}}}})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	if !slices.Contains(ev.all(), deleteShared) || slices.Contains(ev.all(), deleteOwn) {
		t.Errorf("events = %v", ev.all())
	}
}

func TestWorkloadWithOnlyGlobalSecretsIsCleanedUpAtOnce(t *testing.T) {
	c, ev := lifetimeCluster(t)
	resp, err := c.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{
		Name: "web", Image: "nginx", Secrets: []*gen.ServiceSecret{{Name: "shared", Scope: "global"}}}})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	remove(c, resp.WorkloadId)
	state := c.peer.State()
	if len(state.DeletedItems) != 0 || len(state.SecretRecords) != 0 ||
		!slices.Contains(ev.all(), deleteShared) || !slices.Contains(ev.all(), deleteRole) {
		t.Errorf("items %v records %v events %v", state.DeletedItems, state.SecretRecords, ev.all())
	}
}

func TestRemovingAReplicaKeepsSharedSecrets(t *testing.T) {
	c, ev := lifetimeCluster(t)
	if err := setOwn(c); err != nil {
		t.Fatal(err)
	}
	parent := types.Workload{ID: "p", Kind: types.KindContainer, Phase: types.PhasePending,
		Container: &types.ContainerSpec{Name: "web", Image: "nginx", Replicas: 2}}
	child := replicaChild(parent, 0, "web")
	for _, wl := range []types.Workload{parent, child} {
		if err := c.peer.ApplyWorkload(wl); err != nil {
			t.Fatal(err)
		}
	}
	remove(c, child.ID)
	if len(c.peer.State().DeletedItems) != 0 {
		t.Fatal("scaling down moved the shared secrets to Deleted items")
	}
	remove(c, parent.ID)
	if _, ok := c.peer.State().DeletedItems["web"]; !ok || slices.Contains(ev.all(), deleteOwn) {
		t.Errorf("items = %v events = %v", c.peer.State().DeletedItems, ev.all())
	}
}

func TestDeleteOneWorkloadSecret(t *testing.T) {
	c, ev := lifetimeCluster(t)
	id := deployWeb(c)
	unset := func(name string) error {
		_, err := c.ctrl.DeleteWorkloadSecret(context.Background(), &gen.DeleteWorkloadSecretRequest{Workload: "web", Name: name})
		return err
	}
	deleted := func() bool { return slices.Contains(ev.all(), deleteOwn) }

	if err := unset("own"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleted a secret a deployed workload declares: %v", err)
	}
	if err := unset("shared"); status.Code(err) != codes.NotFound {
		t.Errorf("a copy of a global secret is not the workload's own: %v", err)
	}
	remove(c, id) // now in Deleted items, which keeps everything
	if err := unset("own"); status.Code(err) != codes.FailedPrecondition || deleted() {
		t.Errorf("deleted from a held name: %v", err)
	}
	if _, err := c.ctrl.RestoreDeletedItem(context.Background(), &gen.RestoreDeletedItemRequest{Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if err := unset("own"); err != nil || !deleted() {
		t.Fatalf("unset: %v %v", err, ev.all())
	}
	if c.peer.State().SecretRecords["web"].HasOwnSecrets() {
		t.Error("still recorded")
	}
}
