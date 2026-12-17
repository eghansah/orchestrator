package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

func (c *deployCluster) deployChecked(image string, replicas uint32) uint32 {
	c.t.Helper()
	r, err := c.ctrl.Deploy(context.Background(), &gen.DeployRequest{Manifest: &gen.AppManifest{
		Name: "shop", Image: image, Port: 8080, Replicas: replicas, Health: "/up"}})
	if err != nil {
		c.t.Fatal(err)
	}
	return r.Number
}

func (c *deployCluster) reports() *fakeReports { return c.dep.actual.(*fakeReports) }

// expire makes the deploying release's time run out.
func (c *deployCluster) expire(n uint32) {
	c.t.Helper()
	app := c.peer.State().Apps["shop"]
	r, _ := releaseNumbered(app, n)
	// A second record of the same status is not a transition, so go through
	// a controller whose clock has passed the deadline.
	r.Deadline = time.Now().Add(-time.Second)
	c.dep.advance(context.Background(), "shop", r)
}

// servingImages counts running instances by image that pass their check.
func (c *deployCluster) serving() map[string]int {
	out := map[string]int{}
	for _, st := range c.reports().AllStates() {
		for _, ct := range st.Containers {
			if ct.Health != types.Unhealthy {
				wl := c.peer.State().Workloads[ct.WorkloadID]
				image, _, _ := strings.Cut(wl.Container.Image, "@")
				out[image]++
			}
		}
	}
	return out
}

// latest runs cycles until the newest release finishes and returns it.
func (c *deployCluster) latest() types.Release {
	c.t.Helper()
	app := c.peer.State().Apps["shop"]
	return c.run(app.LastNumber)
}

func TestBrokenReleaseLeavesAReplicaServingAndRollsBack(t *testing.T) {
	c, _ := newDeployCluster(t, "a", "b")
	if r := c.run(c.deployChecked("good", 2)); r.Status != types.ReleaseLive {
		t.Fatalf("first: %s %s", r.Status, r.Error)
	}
	c.reports().broken["bad"] = true
	bad := c.deployChecked("bad", 2)
	if r := c.run(bad); r.Status != types.ReleaseDeploying {
		t.Fatalf("broken release: %s %s", r.Status, r.Error)
	}
	if got := c.serving(); got["good"] != 1 {
		t.Fatalf("serving %v, want one good replica left", got)
	}
	c.expire(bad)
	failed, app, _ := c.ctrl.findRelease("shop", bad)
	if failed.Status != types.ReleaseFailed || !strings.Contains(failed.Error, "returned 500") || !willRollBack(app, failed) {
		t.Fatalf("%s %q", failed.Status, failed.Error)
	}
	c.dep.step(context.Background()) // records the restoration
	restored := c.latest()
	if restored.Status != types.ReleaseLive || restored.RollbackOf != 1 {
		t.Fatalf("restoration: %+v", restored)
	}
	for range 3 {
		c.rec.reconcile(context.Background())
	}
	if got := c.serving(); got["good"] != 2 || got["bad"] != 0 {
		t.Fatalf("serving %v", got)
	}
}

func TestFailedRollbackStops(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	c.run(c.deployChecked("good", 1))
	c.reports().broken["good"] = true // what was live no longer works either
	c.reports().broken["bad"] = true
	bad := c.deployChecked("bad", 1)
	c.run(bad)
	c.expire(bad)
	c.dep.step(context.Background())
	back := c.peer.State().Apps["shop"].LastNumber
	c.run(back)
	c.expire(back)
	for range 5 {
		c.dep.step(context.Background())
	}
	app := c.peer.State().Apps["shop"]
	if app.LastNumber != back || app.Releases[len(app.Releases)-1].Status != types.ReleaseFailed || app.Live != 1 {
		t.Fatalf("last %d, live %d", app.LastNumber, app.Live)
	}
}

// With nothing that ever worked there is nothing to restore.
func TestFirstDeployFailingDoesNotRollBack(t *testing.T) {
	c, nodes := newDeployCluster(t, "a")
	nodes[0].reject = "no such image"
	c.run(c.deployChecked("bad", 1))
	for range 3 {
		c.dep.step(context.Background())
	}
	if n := c.peer.State().Apps["shop"].LastNumber; n != 1 {
		t.Fatalf("%d releases", n)
	}
}

func TestSilentNodeIsNotAFailure(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	n := c.deployChecked("img", 1)
	c.dep.step(context.Background())
	c.rec.reconcile(context.Background())
	c.reports().silent["a"] = true
	c.expire(n)
	if r, _, _ := c.ctrl.findRelease("shop", n); r.Status != types.ReleaseDeploying {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
	c.reports().silent["a"] = false
	if r := c.run(n); r.Status != types.ReleaseLive {
		t.Fatalf("after it spoke: %s %q", r.Status, r.Error)
	}
}

// Without a health check, running has to last.
func TestLiveWithoutHealthCheckNeedsToStayUp(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	c.ctrl.minRunning = time.Hour
	n := c.deploy("img", 1)
	for range 5 {
		c.dep.step(context.Background())
		c.rec.reconcile(context.Background())
	}
	if r, _, _ := c.ctrl.findRelease("shop", n); r.Status != types.ReleaseDeploying {
		t.Fatalf("live at once: %s", r.Status)
	}
	c.dep.upSince["shop/1"] = time.Now().Add(-2 * time.Hour)
	c.dep.step(context.Background())
	if r, _, _ := c.ctrl.findRelease("shop", n); r.Status != types.ReleaseLive {
		t.Fatalf("still %s", r.Status)
	}
}

func TestRollbackByHand(t *testing.T) {
	c, _ := newDeployCluster(t, "a")
	ctx := context.Background()
	rollback := func(number uint32) (*gen.Release, error) {
		return c.ctrl.Rollback(ctx, &gen.RollbackRequest{App: "shop", Number: number})
	}
	c.run(c.deploy("one", 1))
	if _, err := rollback(0); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("nothing earlier: %v", err)
	}
	c.run(c.deploy("two", 1))
	r, err := rollback(0)
	if err != nil || r.RollbackOf != 1 || !strings.HasPrefix(r.Image, "one@") {
		t.Fatalf("%v %v", r, err)
	}
	if _, err := rollback(2); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("while one is in flight: %v", err)
	}
	if got := c.run(r.Number); got.Status != types.ReleaseLive {
		t.Fatalf("%s %s", got.Status, got.Error)
	}
	// After a cancelled deploy, the default restores what is live.
	n := c.deploy("three", 1)
	if _, err := c.ctrl.CancelRelease(ctx, &gen.CancelReleaseRequest{App: "shop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rollback(n); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("to a cancelled release: %v", err)
	}
	if r, err = rollback(0); err != nil || r.RollbackOf != 3 {
		t.Fatalf("restore live: %v %v", r, err)
	}
}
