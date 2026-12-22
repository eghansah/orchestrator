package agent

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// fakeCronRunner counts runs and blocks each one until release is closed.
type fakeCronRunner struct {
	runs    atomic.Int32
	release chan struct{}
	ctxErr  atomic.Value // the run context's error when the run ended
}

func (f *fakeCronRunner) run(ctx context.Context, _, _ string, _, _, _ []string, _ bool, _ string, _ time.Duration) (int32, string, int64, bool, error) {
	f.runs.Add(1)
	<-f.release
	if err := ctx.Err(); err != nil {
		f.ctxErr.Store(err)
	}
	return 7, "out", 12, false, nil
}

func cronAgent(t *testing.T, dir string, runner *fakeCronRunner) *Agent {
	t.Helper()
	a := New(nil, Config{NodeID: "n1"})
	a.cronDir = dir
	a.runCron = runner.run
	return a
}

func execReq(id string) *gen.ExecuteCronFiringRequest {
	return &gen.ExecuteCronFiringRequest{FiringId: id, JobId: "j1", Image: "alpine", TimeoutSeconds: 60}
}

func getState(t *testing.T, a *Agent, id string) *gen.GetCronFiringResponse {
	t.Helper()
	res, err := a.GetCronFiring(context.Background(), &gen.GetCronFiringRequest{FiringId: id})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Concurrent and repeated executions of one firing run it once. The run
// outlives a cancelled RPC, and its result is journaled for later callers.
func TestCronFiringRunsOnceAndOutlivesTheRPC(t *testing.T) {
	runner := &fakeCronRunner{release: make(chan struct{})}
	a := cronAgent(t, t.TempDir(), runner)

	// The first caller's RPC is cancelled while the job runs (leader died).
	ctx, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := a.ExecuteCronFiring(ctx, execReq("f1"))
		firstErr <- err
	}()
	waitFor(t, func() bool { return runner.runs.Load() == 1 })
	if got := getState(t, a, "f1").State; got != gen.CronFiringRunState_CRON_RUN_RUNNING {
		t.Fatalf("state while running = %v", got)
	}
	cancel()
	if err := <-firstErr; status.Code(err) != codes.Canceled {
		t.Fatalf("cancelled caller got %v", err)
	}

	// A new leader attaches.
	var wg sync.WaitGroup
	results := make([]*gen.ExecuteCronFiringResponse, 3)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], _ = a.ExecuteCronFiring(context.Background(), execReq("f1"))
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(runner.release)
	wg.Wait()
	for i, r := range results {
		if r == nil || !r.Accepted || r.ExitCode != 7 || r.OutputTail != "out" {
			t.Fatalf("caller %d got %+v", i, r)
		}
	}
	if n := runner.runs.Load(); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
	if err, _ := runner.ctxErr.Load().(error); err != nil {
		t.Fatalf("run context ended with %v; it must not follow the RPC", err)
	}

	// Afterwards the journal answers without running again.
	res := getState(t, a, "f1")
	if res.State != gen.CronFiringRunState_CRON_RUN_FINISHED || res.Result.GetExitCode() != 7 {
		t.Fatalf("after finish: %+v", res)
	}
	again, err := a.ExecuteCronFiring(context.Background(), execReq("f1"))
	if err != nil || again.ExitCode != 7 || runner.runs.Load() != 1 {
		t.Fatalf("re-execute: %+v %v (runs %d)", again, err, runner.runs.Load())
	}
}

// After an agent restart, a firing journaled as started but not finished is
// reported interrupted and never restarted; an unknown one is reported so.
func TestCronJournalAcrossAgentRestart(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeCronRunner{release: make(chan struct{})}
	a := cronAgent(t, dir, runner)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.ExecuteCronFiring(context.Background(), execReq("f1"))
	}()
	waitFor(t, func() bool { return runner.runs.Load() == 1 })

	// The process dies mid-run; a new agent starts on the same data dir.
	restarted := cronAgent(t, dir, &fakeCronRunner{release: make(chan struct{})})
	if got := getState(t, restarted, "f1").State; got != gen.CronFiringRunState_CRON_RUN_INTERRUPTED {
		t.Fatalf("state after restart = %v, want interrupted", got)
	}
	if _, err := restarted.ExecuteCronFiring(context.Background(), execReq("f1")); status.Code(err) != codes.Aborted {
		t.Fatalf("re-execute after restart: %v, want Aborted", err)
	}
	if got := getState(t, restarted, "never").State; got != gen.CronFiringRunState_CRON_RUN_UNKNOWN {
		t.Fatalf("unknown firing state = %v", got)
	}
	// Let the first agent finish writing before the directory is removed.
	close(runner.release)
	<-done
}

// A firing the cluster already resolved is not started (a deposed leader's
// late dispatch), and resolved journal entries are pruned.
func TestCronFiringResolvedByClusterIsNotStarted(t *testing.T) {
	peer, err := internraft.NewInmemPeer("n1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	if err := peer.ClaimCronFiring(types.CronFiring{ID: "f1", JobID: "j1", ScheduledAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := peer.ApplyCronFiringResult(types.CronFiring{ID: "f1", Status: types.FiringFailed}); err != nil {
		t.Fatal(err)
	}
	runner := &fakeCronRunner{release: make(chan struct{})}
	close(runner.release)
	dir := t.TempDir()
	a := cronAgent(t, dir, runner)
	a.cluster = peer

	resp, err := a.ExecuteCronFiring(context.Background(), execReq("f1"))
	if err != nil || resp.Accepted || runner.runs.Load() != 0 {
		t.Fatalf("resolved firing: %+v %v (runs %d)", resp, err, runner.runs.Load())
	}

	// Journal entries: f1 resolved in Raft, f2 unknown to Raft (pruned
	// history), f3 still live in Raft.
	if err := peer.ClaimCronFiring(types.CronFiring{ID: "f3", JobID: "j1", ScheduledAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"f1", "f2", "f3"} {
		if err := a.writeCronJournal(cronJournalEntry{FiringID: id, State: journalFinished, Result: &gen.ExecuteCronFiringResponse{Accepted: true}}); err != nil {
			t.Fatal(err)
		}
	}
	a.pruneCronJournal()
	for id, want := range map[string]bool{"f1": false, "f2": false, "f3": true} {
		if _, err := os.Stat(filepath.Join(dir, id+".json")); (err == nil) != want {
			t.Errorf("journal %s kept=%v, want %v", id, err == nil, want)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
