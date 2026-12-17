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

func appCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	c.ctrl.pin = func(_ context.Context, image string) (string, error) {
		return image + "@sha256:" + strings.Repeat("a", 64), nil
	}
	return c
}

func (c *cluster) release(image string) types.Release {
	c.t.Helper()
	r, err := c.ctrl.CreateRelease(context.Background(), types.AppManifest{Name: "shop", Image: image}, "abc123")
	if err != nil {
		c.t.Fatal(err)
	}
	return r
}

func (c *cluster) move(n uint32, from, to types.ReleaseStatus) error {
	return c.peer.UpdateRelease("shop", n, from, to, "", time.Time{})
}

func TestOneReleaseInFlight(t *testing.T) {
	c := appCluster(t)
	first := c.release("img:1")
	if first.Number != 1 || first.Status != types.ReleasePending || !strings.Contains(first.Image, "@sha256:") {
		t.Fatalf("first release: %+v", first)
	}
	_, err := c.ctrl.CreateRelease(context.Background(), types.AppManifest{Name: "shop", Image: "img:2"}, "")
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second while pending: %v", err)
	}
	// The state machine refuses too, for a leader that did not see the first.
	if _, err := c.peer.CreateRelease("shop", types.Release{}); err == nil {
		t.Fatal("two unfinished releases")
	}
	if err := c.move(1, types.ReleasePending, types.ReleaseCancelled); err != nil {
		t.Fatal(err)
	}
	if second := c.release("img:2"); second.Number != 2 {
		t.Fatalf("second = %d", second.Number)
	}
}

func TestReleaseStatusOnlyMovesForward(t *testing.T) {
	c := appCluster(t)
	c.release("img:1")
	if err := c.move(1, types.ReleasePending, types.ReleaseLive); err == nil {
		t.Error("live without deploying")
	}
	if err := c.move(1, types.ReleasePending, types.ReleaseDeploying); err != nil {
		t.Fatal(err)
	}
	if err := c.move(1, types.ReleasePending, types.ReleaseFailed); err == nil {
		t.Error("acted on a status that has passed")
	}
	if err := c.move(1, types.ReleaseDeploying, types.ReleaseLive); err != nil {
		t.Fatal(err)
	}
	if err := c.move(1, types.ReleaseLive, types.ReleaseFailed); err == nil {
		t.Error("a finished release changed")
	}
	if got := c.peer.State().Apps["shop"].Live; got != 1 {
		t.Errorf("live = %d", got)
	}
}

func TestOldReleasesArePrunedButNotTheLiveOne(t *testing.T) {
	c := appCluster(t)
	c.release("img:good")
	for _, to := range []types.ReleaseStatus{types.ReleaseDeploying, types.ReleaseLive} {
		from := types.ReleasePending
		if to == types.ReleaseLive {
			from = types.ReleaseDeploying
		}
		if err := c.move(1, from, to); err != nil {
			t.Fatal(err)
		}
	}
	for range types.ReleaseHistory + 5 {
		r := c.release("img:bad")
		if err := c.move(r.Number, types.ReleasePending, types.ReleaseFailed); err != nil {
			t.Fatal(err)
		}
	}
	releases := c.peer.State().Apps["shop"].Releases
	last := uint32(types.ReleaseHistory + 6)
	if len(releases) != types.ReleaseHistory || releases[0].Number != 1 || releases[len(releases)-1].Number != last {
		t.Fatalf("%d releases, first %d, last %d", len(releases), releases[0].Number, releases[len(releases)-1].Number)
	}
	resp, err := c.ctrl.ListReleases(context.Background(), &gen.ListReleasesRequest{App: "shop"})
	if err != nil || resp.Releases[0].Number != last || !resp.Releases[len(resp.Releases)-1].Current {
		t.Fatalf("list: %v", err)
	}
}

func TestInvalidManifestRecordsNothing(t *testing.T) {
	c := appCluster(t)
	for _, m := range []types.AppManifest{
		{Name: "Shop", Image: "a"}, {Name: "-x", Image: "a"}, {Name: "shop"},
		{Name: "shop", Image: "a", Health: "/up"}, {Name: "shop", Image: "a", Port: 70000},
	} {
		if _, err := c.ctrl.CreateRelease(context.Background(), m, ""); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%+v: %v", m, err)
		}
	}
	if n := len(c.peer.State().Apps); n != 0 {
		t.Errorf("%d apps", n)
	}
}

// Followers must not record releases while one of them would stop on the command.
func TestReleasesWaitForEveryNodeToUpgrade(t *testing.T) {
	c := appCluster(t)
	c.addNode("old")
	if _, err := c.ctrl.CreateRelease(context.Background(), types.AppManifest{Name: "shop", Image: "a"}, ""); err == nil {
		t.Fatal("recorded with an older node in the cluster")
	}
}
