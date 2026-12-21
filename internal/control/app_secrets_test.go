package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// appSecretsCluster serves the app "web", whose OpenBao paths the stand-in knows.
func appSecretsCluster(t *testing.T) *cluster {
	t.Helper()
	c, _ := lifetimeCluster(t)
	c.ctrl.pin = func(_ context.Context, image string) (string, error) {
		return image + "@sha256:" + strings.Repeat("a", 64), nil
	}
	return c
}

func deployApp(c *cluster) error {
	_, err := c.ctrl.Deploy(context.Background(), &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: "web", Image: "nginx", Secrets: []*gen.AppSecret{{Name: "own"}, {Name: "shared", Global: "shared"}},
	}})
	return err
}

func TestAppDeployRefusesSecretWithoutValue(t *testing.T) {
	c := appSecretsCluster(t)
	err := deployApp(c)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "ctl secret set --workload web --name own") {
		t.Fatalf("deploy = %v", err)
	}
	if len(c.peer.State().Apps) != 0 {
		t.Fatal("a refused release was recorded")
	}
	if err := setOwn(c); err != nil {
		t.Fatal(err)
	}
	if err := deployApp(c); err != nil {
		t.Fatal(err)
	}
	r := c.peer.State().Apps["web"].Releases[0]
	got := appWorkload("web", r).Container.Secrets
	if len(got) != 2 || got[0].EffectiveScope() != types.SecretScopeWorkload || got[1].EffectiveScope() != types.SecretScopeGlobal {
		t.Fatalf("workload secrets = %+v", got)
	}
}

func TestAppDeployRefusesUnknownGlobalSecret(t *testing.T) {
	c := appSecretsCluster(t)
	_, err := c.ctrl.Deploy(context.Background(), &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: "web", Image: "nginx", Secrets: []*gen.AppSecret{{Name: "KEY", Global: "nope"}},
	}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `"nope" not found`) {
		t.Fatalf("deploy = %v", err)
	}
}

// Changing between one instance and several removes the workload and creates
// another; that must not move the app's secrets to Deleted items.
func TestAppKeepsSecretsWhenItReplacesItsWorkload(t *testing.T) {
	c := appSecretsCluster(t)
	if err := setOwn(c); err != nil {
		t.Fatal(err)
	}
	if _, err := c.peer.CreateRelease("web", types.Release{CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	wl := types.Workload{ID: types.AppObjectID("web"), Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "web"}}
	if err := c.ctrl.keepRemovedSecrets(context.Background(), wl); err != nil {
		t.Fatal(err)
	}
	if _, held := c.peer.State().DeletedItems["web"]; held {
		t.Fatal("secrets held while the app still exists")
	}
	if err := c.peer.SetAppState("web", false, true); err != nil {
		t.Fatal(err)
	}
	if err := c.ctrl.keepRemovedSecrets(context.Background(), wl); err != nil {
		t.Fatal(err)
	}
	if _, held := c.peer.State().DeletedItems["web"]; !held {
		t.Fatal("secrets of a removed app are not in Deleted items")
	}
}

func TestAppSecretsNeedEveryNodeUpgraded(t *testing.T) {
	c := appSecretsCluster(t)
	if err := setOwn(c); err != nil {
		t.Fatal(err)
	}
	c.setNode(types.Node{ID: "old", Address: "old:7946", Status: types.NodeHealthy, ProtocolVersion: 8})
	if err := deployApp(c); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "old") {
		t.Fatalf("deploy with an older node = %v", err)
	}
}
