package raft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// pruneBoundaryCommands builds a command sequence where two attempts of the
// same scheduled time straddle the history cutoff: attempt 1 (Lost) and
// attempt 2 (Failed) at t0, then maxCronHistory-1 later successes, so exactly
// one firing must be pruned.
func pruneBoundaryCommands() []func(t *testing.T, f *fsm) {
	t0 := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	var cmds []func(t *testing.T, f *fsm)
	add := func(id string, at time.Time, status types.FiringStatus) {
		cmds = append(cmds, func(t *testing.T, f *fsm) {
			t.Helper()
			if res := applyCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: id, JobID: "j1", ScheduledAt: at, Status: types.FiringClaimed}); res != nil {
				t.Fatalf("claim %s: %v", id, res)
			}
			if res := applyCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: id, Status: status}); res != nil {
				t.Fatalf("result %s: %v", id, res)
			}
		})
	}
	// IDs chosen so ID order is the reverse of attempt order: a sort that
	// fell back to ID before Attempt would prune the wrong one.
	add("z-attempt1", t0, types.FiringLost)
	add("a-attempt2", t0, types.FiringFailed)
	for i := 1; i < maxCronHistory; i++ {
		add(fmt.Sprintf("later-%02d", i), t0.Add(time.Duration(i)*time.Minute), types.FiringSucceeded)
	}
	return cmds
}

func retainedIDs(f *fsm) []string {
	var ids []string
	for id := range f.State().CronFirings {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func TestCronHistoryPruningIsDeterministic(t *testing.T) {
	var wantIDs []string
	var wantSnap []byte
	// Map iteration order is randomized per map, so independently built FSMs
	// would disagree within a few runs if pruning depended on it.
	for run := 0; run < 30; run++ {
		f := newFSM()
		for _, apply := range pruneBoundaryCommands() {
			apply(t, f)
		}
		ids := retainedIDs(f)
		snap, err := json.Marshal(f.State())
		if err != nil {
			t.Fatal(err)
		}
		if run == 0 {
			wantIDs, wantSnap = ids, snap
			continue
		}
		if fmt.Sprint(ids) != fmt.Sprint(wantIDs) {
			t.Fatalf("run %d retained %v, run 0 retained %v", run, ids, wantIDs)
		}
		if !bytes.Equal(snap, wantSnap) {
			t.Fatalf("run %d produced a different snapshot", run)
		}
	}

	if len(wantIDs) != maxCronHistory {
		t.Fatalf("retained %d firings, want %d", len(wantIDs), maxCronHistory)
	}
	f := newFSM()
	for _, apply := range pruneBoundaryCommands() {
		apply(t, f)
	}
	firings := f.State().CronFirings
	if _, ok := firings["z-attempt1"]; ok {
		t.Error("attempt 1 retained; the oldest attempt at the cutoff should be pruned")
	}
	if fr, ok := firings["a-attempt2"]; !ok || fr.Attempt != 2 {
		t.Errorf("attempt 2 at the cutoff not retained (present=%v, attempt=%d)", ok, fr.Attempt)
	}
}

func TestCronHistoryPruningUniqueTimestamps(t *testing.T) {
	f := newFSM()
	t0 := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxCronHistory+5; i++ {
		id := fmt.Sprintf("f%03d", i)
		if res := applyCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: id, JobID: "j1", ScheduledAt: t0.Add(time.Duration(i) * time.Minute)}); res != nil {
			t.Fatalf("claim: %v", res)
		}
		if res := applyCmd(t, f, cmdApplyCronFiringResult, types.CronFiring{ID: id, Status: types.FiringSucceeded}); res != nil {
			t.Fatalf("result: %v", res)
		}
	}
	ids := retainedIDs(f)
	if len(ids) != maxCronHistory || ids[0] != "f005" {
		t.Fatalf("retained %d firings starting at %s, want %d starting at f005", len(ids), ids[0], maxCronHistory)
	}
}
