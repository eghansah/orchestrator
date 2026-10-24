package control

import (
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// claimedByOldLeader commits a job and a firing claimed under a previous
// leader on node, claimedAgo in the past.
func claimedByOldLeader(c *cluster, tag types.DeliveryTag, node string, claimedAgo time.Duration) types.CronFiring {
	c.t.Helper()
	job := types.CronJobSpec{ID: "j1", Name: "nightly", Schedule: "0 3 * * *", Image: "alpine", Timeout: time.Minute, DeliveryTag: tag}
	if err := c.peer.ApplyCronJob(job); err != nil {
		c.t.Fatal(err)
	}
	fr := types.CronFiring{ID: "f1", JobID: "j1", NodeID: node, ScheduledAt: time.Date(2026, 10, 24, 3, 0, 0, 0, time.UTC),
		Status: types.FiringClaimed, ClaimedAt: time.Now().Add(-claimedAgo)}
	if err := c.peer.ClaimCronFiring(fr); err != nil {
		c.t.Fatal(err)
	}
	return c.peer.State().CronFirings["f1"]
}

func firing(c *cluster, id string) types.CronFiring { return c.peer.State().CronFirings[id] }

// waitFiring waits for firing id to reach a terminal status.
func waitFiring(c *cluster, id string) types.CronFiring {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		fr := firing(c, id)
		if fr.Status != types.FiringClaimed && fr.Status != types.FiringRunning {
			return fr
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("firing %s still %v", id, fr.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCronRecoveryNeverStarted(t *testing.T) {
	for _, tc := range []struct {
		tag  types.DeliveryTag
		want types.FiringStatus
	}{
		{types.AtMostOnce, types.FiringFailed},
		{types.AtLeastOnce, types.FiringLost},
	} {
		c := newCluster(t)
		node := c.addNode("n0")
		claimedByOldLeader(c, tc.tag, "n0", time.Minute)
		cs := NewCronScheduler(c.ctrl)

		cs.recoverFirings(c.peer.State())
		if got := firing(c, "f1").Status; got != tc.want {
			t.Fatalf("%v: status %v, want %v", tc.tag, got, tc.want)
		}
		if len(node.executions()) != 0 {
			t.Fatalf("%v: recovery ran the job", tc.tag)
		}
		if tc.tag == types.AtLeastOnce {
			// The retry sweep claims a second attempt for the same slot.
			cs.retrySweep(t.Context(), c.peer.State())
			var retried bool
			for _, fr := range c.peer.State().CronFirings {
				retried = retried || (fr.Attempt == 2 && fr.ScheduledAt.Equal(firing(c, "f1").ScheduledAt))
			}
			if !retried {
				t.Fatal("at-least-once firing not retried after recovery marked it lost")
			}
		}
	}
}

// A claim younger than the grace period may still be dispatched by the
// previous leader, so "never started" is not acted on yet.
func TestCronRecoveryWaitsOutRecentClaims(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	claimedByOldLeader(c, types.AtMostOnce, "n0", 0)
	NewCronScheduler(c.ctrl).recoverFirings(c.peer.State())
	if got := firing(c, "f1").Status; got != types.FiringClaimed {
		t.Fatalf("status %v, want claimed", got)
	}
}

func TestCronRecoveryCommitsJournaledResult(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	claimedByOldLeader(c, types.AtMostOnce, "n0", time.Minute)
	node.cron = map[string]*gen.GetCronFiringResponse{"f1": {State: gen.CronFiringRunState_CRON_RUN_FINISHED,
		Result: &gen.ExecuteCronFiringResponse{Accepted: true, ExitCode: 0, OutputTail: "done"}}}

	NewCronScheduler(c.ctrl).recoverFirings(c.peer.State())
	if fr := firing(c, "f1"); fr.Status != types.FiringSucceeded || fr.OutputTail != "done" {
		t.Fatalf("firing = %v %q", fr.Status, fr.OutputTail)
	}
	if len(node.executions()) != 0 {
		t.Fatal("recovered result by rerunning the job")
	}
}

func TestCronRecoveryAttachesToRunningFiring(t *testing.T) {
	c := newCluster(t)
	node := c.addNode("n0")
	claimedByOldLeader(c, types.AtMostOnce, "n0", time.Minute)
	node.cron = map[string]*gen.GetCronFiringResponse{"f1": {State: gen.CronFiringRunState_CRON_RUN_RUNNING}}
	cs := NewCronScheduler(c.ctrl)

	cs.recoverFirings(c.peer.State())
	// While attached, later ticks leave it to the attached goroutine.
	cs.recoverFirings(c.peer.State())
	if fr := waitFiring(c, "f1"); fr.Status != types.FiringSucceeded {
		t.Fatalf("status %v", fr.Status)
	}
	if got := node.executions(); len(got) != 1 {
		t.Fatalf("ExecuteCronFiring calls = %v, want one attach", got)
	}
}

func TestCronRecoveryInterruptedAndUnreachable(t *testing.T) {
	// The agent restarted mid-run: outcome unknown.
	c := newCluster(t)
	node := c.addNode("n0")
	claimedByOldLeader(c, types.AtLeastOnce, "n0", time.Minute)
	node.cron = map[string]*gen.GetCronFiringResponse{"f1": {State: gen.CronFiringRunState_CRON_RUN_INTERRUPTED}}
	NewCronScheduler(c.ctrl).recoverFirings(c.peer.State())
	if got := firing(c, "f1").Status; got != types.FiringLost {
		t.Fatalf("interrupted at-least-once: %v, want lost", got)
	}

	// Unreachable node: wait out timeout + slack + grace, then give up.
	for _, tc := range []struct {
		ago  time.Duration
		want types.FiringStatus
	}{{time.Minute, types.FiringClaimed}, {time.Hour, types.FiringFailed}} {
		c := newCluster(t)
		c.setNode(types.Node{ID: "down", Address: "127.0.0.1:1", Status: types.NodeHealthy})
		claimedByOldLeader(c, types.AtMostOnce, "down", tc.ago)
		NewCronScheduler(c.ctrl).recoverFirings(c.peer.State())
		if got := firing(c, "f1").Status; got != tc.want {
			t.Fatalf("unreachable for %v: %v, want %v", tc.ago, got, tc.want)
		}
	}
}

// Retries share ScheduledAt; the cap must count attempts, not stop at the
// first one found.
func TestCronRetryCapWithSharedTimestamp(t *testing.T) {
	c := newCluster(t)
	c.addNode("n0")
	job := types.CronJobSpec{ID: "j1", Name: "j", Schedule: "* * * * *", Image: "alpine", Timeout: time.Minute, DeliveryTag: types.AtLeastOnce}
	if err := c.peer.ApplyCronJob(job); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 24, 3, 0, 0, 0, time.UTC)
	for _, id := range []string{"c", "b", "a"} { // IDs sort opposite to attempts
		if err := c.peer.ClaimCronFiring(types.CronFiring{ID: id, JobID: "j1", ScheduledAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := c.peer.ApplyCronFiringResult(types.CronFiring{ID: id, Status: types.FiringLost}); err != nil {
			t.Fatal(err)
		}
	}
	NewCronScheduler(c.ctrl).retrySweep(t.Context(), c.peer.State())
	if n := len(c.peer.State().CronFirings); n != maxCronAutoRetries {
		t.Fatalf("%d firings after the sweep, want %d (cap reached)", n, maxCronAutoRetries)
	}
}
