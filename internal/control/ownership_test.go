package control

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

func (c *deployCluster) addDomain(id, name string) {
	c.t.Helper()
	if err := c.peer.ApplyDomain(types.Domain{ID: id, Name: name, Enabled: true}); err != nil {
		c.t.Fatal(err)
	}
}

func (c *deployCluster) deployOn(domain, image string, replicas uint32) (uint32, error) {
	r, err := c.ctrl.Deploy(context.Background(), &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: "shop", Image: image, Port: 8080, Replicas: replicas, Domain: domain}})
	if err != nil {
		return 0, err
	}
	return r.Number, nil
}

func (c *deployCluster) mustDeployOn(domain string) {
	c.t.Helper()
	n, err := c.deployOn(domain, "img", 1)
	if err != nil {
		c.t.Fatal(err)
	}
	if r := c.run(n); r.Status != types.ReleaseLive {
		c.t.Fatalf("%s %s", r.Status, r.Error)
	}
}

func (c *deployCluster) steps() {
	for range 6 {
		c.dep.step(context.Background())
		c.rec.reconcile(context.Background())
	}
}

func TestAppIsServedOnItsDomain(t *testing.T) {
	c, _ := newDeployCluster(t, "a", "b")
	c.addDomain("d1", "shop.example.com")
	c.addDomain("d2", "new.example.com")
	n, err := c.deployOn("shop.example.com", "img", 2)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is exposed before the app is up.
	if len(c.peer.State().IngressRules) != 0 {
		t.Fatal("ingress before the release is live")
	}
	if r := c.run(n); r.Status != types.ReleaseLive {
		t.Fatalf("%s %s", r.Status, r.Error)
	}
	rule := c.peer.State().IngressRules["app-shop"]
	if rule.Host != "shop.example.com" || rule.ContainerFQDN != "shop" || rule.ContainerPort != 8080 || rule.SystemPort == 0 {
		t.Fatalf("rule %+v", rule)
	}
	c.mustDeployOn("new.example.com")
	moved := c.peer.State().IngressRules["app-shop"]
	if moved.Host != "new.example.com" || moved.SystemPort != rule.SystemPort || len(c.peer.State().IngressRules) != 1 {
		t.Fatalf("after moving: %+v", moved)
	}
	c.mustDeployOn("")
	if len(c.peer.State().IngressRules) != 0 {
		t.Fatal("rule kept after the domain was dropped")
	}
}

func TestDomainMustExistAndBeFree(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	if _, err := c.deployOn("shop.example.com", "img", 1); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("missing domain: %v", err)
	}
	c.addDomain("d1", "shop.example.com")
	if err := c.peer.ApplyIngress(types.IngressRule{ID: "mine", DomainID: "d1", Host: "shop.example.com", ContainerFQDN: "other", ContainerPort: 80}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.deployOn("shop.example.com", "img", 1); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("taken domain: %v", err)
	}
	if len(c.peer.State().Apps) != 0 || c.peer.State().IngressRules["mine"].ContainerFQDN != "other" {
		t.Fatal("something changed")
	}
}

func TestAppObjectsCannotBeEditedByHand(t *testing.T) {
	c, _ := newDeployCluster(t, "a", "b")
	c.addDomain("d1", "shop.example.com")
	n, _ := c.deployOn("shop.example.com", "img", 2)
	c.run(n)
	ctx := context.Background()
	refused := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: %v", what, err)
		}
	}
	for id := range c.peer.State().Workloads { // the parent and both replicas
		_, err := c.ctrl.RemoveWorkload(ctx, &gen.RemoveWorkloadRequest{WorkloadId: id})
		refused("remove "+id, err)
	}
	_, err := c.ctrl.DeleteIngress(ctx, &gen.DeleteIngressRequest{RuleId: "app-shop"})
	refused("delete rule", err)
	_, err = c.ctrl.CreateIngress(ctx, &gen.CreateIngressRequest{Host: "SHOP.example.com", ContainerFqdn: "x", ContainerPort: 1})
	refused("take the address", err)
	refused("delete domain", c.ctrl.CheckDomainInUse("d1"))
	_, _, err = c.ctrl.RedeployKeepingData(ctx, types.Workload{Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "shop", Image: "x"}})
	refused("redeploy in place", err)
	// Another path on the same domain is fine.
	if _, err := c.ctrl.CreateIngress(ctx, &gen.CreateIngressRequest{Host: "shop.example.com", PathPrefix: "/api", ContainerFqdn: "x", ContainerPort: 1}); err != nil {
		t.Errorf("other path: %v", err)
	}
	if got := len(c.peer.State().Workloads); got != 3 {
		t.Errorf("%d workloads", got)
	}
}

func TestRemoveAppLeavesOthersAlone(t *testing.T) {
	c, nodes := newDeployCluster(t, "a", "b")
	c.addDomain("d1", "shop.example.com")
	n, _ := c.deployOn("shop.example.com", "img", 2)
	c.run(n)
	applyWL(c.cluster, types.Workload{ID: "other", Kind: types.KindContainer, NodeID: "a", Phase: types.PhaseStopped,
		Container: &types.ContainerSpec{Name: "other", Image: "x"}})
	ctx := context.Background()

	plan, err := c.ctrl.RemoveApp(ctx, &gen.RemoveAppRequest{App: "shop", DryRun: true})
	if err != nil || len(plan.Objects) != 3 || c.peer.State().Apps["shop"].Removing {
		t.Fatalf("dry run: %v %v", plan.GetObjects(), err)
	}
	nodes[0].setFailRemove(true) // partial removal is resumed
	nodes[1].setFailRemove(true)
	if _, err := c.ctrl.RemoveApp(ctx, &gen.RemoveAppRequest{App: "shop"}); err != nil {
		t.Fatal(err)
	}
	c.steps()
	if _, ok := c.peer.State().Apps["shop"]; !ok {
		t.Fatal("record dropped while its containers remain")
	}
	if _, err := c.deployOn("", "img", 1); err == nil {
		t.Error("deployed while being removed")
	}
	nodes[0].setFailRemove(false)
	nodes[1].setFailRemove(false)
	c.steps()
	state := c.peer.State()
	if len(state.Apps) != 0 || len(state.IngressRules) != 0 || len(state.Workloads) != 1 || len(state.Domains) != 1 {
		t.Fatalf("apps %d, rules %d, workloads %d, domains %d", len(state.Apps), len(state.IngressRules), len(state.Workloads), len(state.Domains))
	}
}

func TestDetachedAppIsLeftAlone(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	c.addDomain("d1", "shop.example.com")
	c.mustDeployOn("shop.example.com")
	ctx := context.Background()
	n, _ := c.deployOn("shop.example.com", "img2", 1) // unfinished
	if _, err := c.ctrl.DetachApp(ctx, &gen.DetachAppRequest{App: "shop"}); err != nil {
		t.Fatal(err)
	}
	c.steps()
	if r, _, _ := c.ctrl.findRelease("shop", n); r.Status != types.ReleaseCancelled {
		t.Errorf("unfinished release: %s", r.Status)
	}
	if _, err := c.deployOn("", "img", 1); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("redeploy would adopt: %v", err)
	}
	// Now the objects are ordinary ones.
	if _, err := c.ctrl.DeleteIngress(ctx, &gen.DeleteIngressRequest{RuleId: "app-shop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ctrl.RemoveWorkload(ctx, &gen.RemoveWorkloadRequest{WorkloadId: "app-shop"}); err != nil {
		t.Fatal(err)
	}
	c.mustDeployOn("shop.example.com")
	if c.peer.State().Apps["shop"].Detached {
		t.Error("still detached after deploying afresh")
	}
}

// A partly published app (workload up, no rule yet) is finished, not repeated.
func TestPublishResumes(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	c.addDomain("d1", "shop.example.com")
	c.mustDeployOn("shop.example.com")
	before := c.peer.State().IngressRules["app-shop"]
	r, _, _ := c.ctrl.findRelease("shop", 1)
	r.Deadline = time.Now().Add(time.Minute)
	if err := c.dep.publish("shop", r); err != nil {
		t.Fatal(err)
	}
	if after := c.peer.State().IngressRules; len(after) != 1 || after["app-shop"] != before {
		t.Fatalf("%+v", after)
	}
}
