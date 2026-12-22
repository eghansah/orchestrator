package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestUnhealthyContainerIsRestarted(t *testing.T) {
	for _, policy := range []types.RestartPolicy{"", types.RestartNever} {
		c := newCluster(t)
		a := c.addNode("a")
		c.upgraded()
		wl := plain("web")
		wl.NodeID, wl.Phase, wl.Container.RestartPolicy = "a", types.PhaseRunning, policy
		wl.PlacedAt = time.Now().Add(-time.Hour)
		if _, err := c.peer.CreateWorkload(wl); err != nil {
			t.Fatal(err)
		}
		report := func(health string) {
			c.rec.actual = fixedActual{"a": {NodeID: "a", ReportedAt: time.Now().Add(time.Second),
				Containers: []types.ActualContainer{{WorkloadID: "web", Name: "web", State: types.StateRunning,
					Health: health, HealthDetail: "returned 500"}}}}
			c.rec.reconcile(context.Background())
		}
		report(types.Healthy)
		report(types.Unhealthy)
		if policy == types.RestartNever {
			if len(a.restarted) != 0 {
				t.Fatalf("restart policy never: restarted %v", a.restarted)
			}
			continue
		}
		if !slices.Equal(a.restarted, []string{"web"}) {
			t.Fatalf("restarted %v", a.restarted)
		}
		// Still unhealthy, but just restarted: it gets the grace period.
		report(types.Unhealthy)
		report("")
		if len(a.restarted) != 1 {
			t.Fatalf("restarted again at once: %v", a.restarted)
		}
		if why := c.ctrl.retryNote("web").Reason; !strings.Contains(why, "returned 500") {
			t.Fatalf("note %q", why)
		}
		report(types.Healthy)
		if why := c.ctrl.retryNote("web").Reason; why != "" {
			t.Fatalf("note kept: %q", why)
		}
	}
}

func TestRestartDelayGrowsAndStops(t *testing.T) {
	for count, want := range map[uint32]time.Duration{0: 0, 1: time.Minute, 3: 4 * time.Minute, 6: 30 * time.Minute, 500: 30 * time.Minute} {
		if got := restartDelay(count); got != want {
			t.Errorf("after %d: %v, want %v", count, got, want)
		}
	}
}
