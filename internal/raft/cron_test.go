package raft

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/pkg/types"
)

// applyCronCmd is a self-contained equivalent of the applyCmd test helper
// (kept separate, not shared, so this file has no dependency on any other
// test file in this package).
func applyCronCmd(t *testing.T, f *fsm, typ cmdType, payload any) any {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	cmdData, err := json.Marshal(command{Type: typ, Data: data})
	if err != nil {
		t.Fatalf("marshal command: %v", err)
	}
	return f.Apply(&raft.Log{Data: cmdData})
}

func TestCronFiringUniqueClaimRejected(t *testing.T) {
	f := newFSM()
	t1 := time.Unix(1000, 0)

	if res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed}); res != nil {
		t.Fatalf("first claim: %v", res)
	}
	res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f2", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed})
	if res == nil {
		t.Fatal("expected error claiming a firing already Claimed for the same (job, scheduled_at), got nil")
	}
}

func TestCronFiringRetryAfterLostAllowed(t *testing.T) {
	f := newFSM()
	t1 := time.Unix(1000, 0)

	if res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed}); res != nil {
		t.Fatalf("first claim: %v", res)
	}
	if res := applyCronCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringLost, FinishedAt: time.Now()}); res != nil {
		t.Fatalf("mark lost: %v", res)
	}
	res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f2", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed})
	if res != nil {
		t.Fatalf("expected retry claim after Lost to succeed, got: %v", res)
	}
	got := f.State().CronFirings["f2"]
	if got.Attempt != 2 {
		t.Fatalf("expected retry Attempt == 2, got %d", got.Attempt)
	}
}

func TestCronFiringRetryAfterFailedAllowed(t *testing.T) {
	f := newFSM()
	t1 := time.Unix(1000, 0)

	if res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed}); res != nil {
		t.Fatalf("first claim: %v", res)
	}
	if res := applyCronCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringFailed, ExitCode: 1, FinishedAt: time.Now()}); res != nil {
		t.Fatalf("mark failed: %v", res)
	}
	res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f2", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed})
	if res != nil {
		t.Fatalf("expected retry claim after Failed to succeed, got: %v", res)
	}
}

func TestCronFiringSucceededBlocksReclaim(t *testing.T) {
	f := newFSM()
	t1 := time.Unix(1000, 0)

	if res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed}); res != nil {
		t.Fatalf("first claim: %v", res)
	}
	if res := applyCronCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringSucceeded, ExitCode: 0, FinishedAt: time.Now()}); res != nil {
		t.Fatalf("mark succeeded: %v", res)
	}
	res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f2", JobID: "job1", ScheduledAt: t1, Status: types.FiringClaimed})
	if res == nil {
		t.Fatal("expected error reclaiming a firing that already Succeeded, got nil")
	}
}

func TestCronFiringHistoryPruned(t *testing.T) {
	f := newFSM()

	total := maxCronHistory + 10
	for i := 0; i < total; i++ {
		scheduledAt := time.Unix(int64(1000+i), 0)
		id := "f" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		if res := applyCronCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: id, JobID: "job1", ScheduledAt: scheduledAt, Status: types.FiringClaimed}); res != nil {
			t.Fatalf("claim %d: %v", i, res)
		}
		if res := applyCronCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: id, Status: types.FiringSucceeded, FinishedAt: time.Now()}); res != nil {
			t.Fatalf("result %d: %v", i, res)
		}
	}

	firings := f.State().CronFirings
	if len(firings) != maxCronHistory {
		t.Fatalf("expected %d firings retained after pruning, got %d", maxCronHistory, len(firings))
	}
	// The oldest-scheduled firings (i=0..9) should have been pruned; the
	// most recent maxCronHistory should remain.
	oldestRemaining := time.Unix(1000+int64(total-maxCronHistory), 0)
	for _, fr := range firings {
		if fr.ScheduledAt.Before(oldestRemaining) {
			t.Fatalf("expected all remaining firings scheduled at or after %s, found one at %s", oldestRemaining, fr.ScheduledAt)
		}
	}
}

func TestCronJobNameUniqueness(t *testing.T) {
	f := newFSM()

	if res := applyCronCmd(t, f, cmdApplyCronJob, types.CronJobSpec{ID: "j1", Name: "backup", Schedule: "* * * * *", Image: "alpine"}); res != nil {
		t.Fatalf("first job create: %v", res)
	}
	res := applyCronCmd(t, f, cmdApplyCronJob, types.CronJobSpec{ID: "j2", Name: "backup", Schedule: "* * * * *", Image: "alpine"})
	if res == nil {
		t.Fatal("expected error creating second cron job with duplicate name, got nil")
	}

	// Re-applying the same ID (an update, e.g. pause/resume) with the same
	// name must not collide with itself.
	res = applyCronCmd(t, f, cmdApplyCronJob, types.CronJobSpec{ID: "j1", Name: "backup", Schedule: "* * * * *", Image: "alpine", Paused: true})
	if res != nil {
		t.Fatalf("expected update of same job to succeed, got: %v", res)
	}
}

// Terminal firings are final, and Running only follows Claimed.
func TestCronFiringTransitionsAreFenced(t *testing.T) {
	f := newFSM()
	if res := applyCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "j1", ScheduledAt: time.Now()}); res != nil {
		t.Fatal(res)
	}
	if res := applyCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringRunning}); res == nil {
		t.Error("non-terminal result accepted")
	}
	if res := applyCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringSucceeded, OutputTail: "first"}); res != nil {
		t.Fatal(res)
	}
	if res := applyCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: "f1", Status: types.FiringFailed, OutputTail: "late"}); res == nil {
		t.Error("late result overwrote a terminal firing")
	}
	if res := applyCmd(t, f, cmdMarkCronFiringRunning, types.CronFiring{ID: "f1", StartedAt: time.Now()}); res == nil {
		t.Error("terminal firing moved back to running")
	}
	if fr := f.State().CronFirings["f1"]; fr.Status != types.FiringSucceeded || fr.OutputTail != "first" {
		t.Fatalf("firing = %v %q, want the first result kept", fr.Status, fr.OutputTail)
	}
}
