//go:build live

package agent

import (
	"context"
	"os"
	"testing"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
)

// TestLiveCronFiringSurvivesCancelledRPC runs against a real rootless nerdctl:
//
//	go test -tags live -run LiveCron ./internal/agent/
//
// It uses the scratch namespace $NERDCTL_LIVE_NAMESPACE (default
// orchestrator-cron-journal-live), which must already hold alpine:latest.
// Cancelling the RPC (the leader dying) must neither kill the job nor lose
// its result: the run finishes and its exit code is journaled.
func TestLiveCronFiringSurvivesCancelledRPC(t *testing.T) {
	ns := os.Getenv("NERDCTL_LIVE_NAMESPACE")
	if ns == "" {
		ns = "orchestrator-cron-journal-live"
	}
	nc, err := nerdctl.NewClient("", ns, "", t.TempDir(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	a := New(nc, Config{NodeID: "live"})
	req := &gen.ExecuteCronFiringRequest{FiringId: "livejournal", JobId: "j", Image: "alpine:latest",
		Command: []string{"sh", "-c", "sleep 3; echo finished; exit 4"}, TimeoutSeconds: 60}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := a.ExecuteCronFiring(ctx, req); err == nil {
		t.Fatal("expected the 1s RPC to be cut off")
	}

	deadline := time.Now().Add(90 * time.Second)
	for {
		res, err := a.GetCronFiring(context.Background(), &gen.GetCronFiringRequest{FiringId: req.FiringId})
		if err != nil {
			t.Fatal(err)
		}
		if res.State == gen.CronFiringRunState_CRON_RUN_FINISHED {
			if r := res.Result; !r.Accepted || r.ExitCode != 4 || r.OutputTail != "finished\n" {
				t.Fatalf("journaled result = %+v", r)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %v after 90s", res.State)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
