package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logsAgent serves `ps` with a stack's services, a standalone container of
// another workload and an unmanaged system container, and records each `logs`
// call as "<container> <tail>" in the returned file.
func logsAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	ps := `{"ID":"1","Names":"shop-db-1","Status":"Up","Labels":"com.docker.compose.project=shop,com.docker.compose.service=db,orchestrator.workload-id=w1"}
{"ID":"2","Names":"shop-api-1","Status":"Exited (1) 2 seconds ago","Labels":"com.docker.compose.project=shop,com.docker.compose.service=api,orchestrator.workload-id=w1"}
{"ID":"3","Names":"other","Status":"Up","Labels":"orchestrator.workload-id=w2"}
{"ID":"4","Names":"ingressd","Status":"Up","Labels":""}
{"ID":"5","Names":"shop-broken-1","Status":"Up","Labels":"com.docker.compose.project=shop,com.docker.compose.service=broken,orchestrator.workload-id=w1"}
`
	if err := os.WriteFile(filepath.Join(dir, "ps.jsonl"), []byte(ps), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
d=$(dirname "$0")
case " $* " in
  *" ps "*) cat "$d/ps.jsonl"; exit 0;;
  *" logs "*)
    tail=""; prev=""; name=""
    for a in "$@"; do
      [ "$prev" = "--tail" ] && tail=$a
      prev=$a; name=$a
    done
    echo "$name $tail" >> "$d/calls"
    case "$name" in
      shop-api-1) echo "api: listening"; echo "api: panic: no such table"; exit 0;;
      shop-db-1) echo "db: ready"; exit 0;;
      shop-broken-1) echo "no such container" >&2; exit 1;;
      other) echo "other: hi"; exit 0;;
    esac
    exit 0;;
esac
exit 0
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	nc, err := nerdctl.NewClient(bin, "test", "", dir, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return New(nc, Config{NodeID: "n1"}), calls
}

func recorded(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestGetContainerLogsReadsOnlyTheWorkloadsContainers(t *testing.T) {
	a, calls := logsAgent(t)
	resp, err := a.GetContainerLogs(context.Background(), &gen.GetContainerLogsRequest{WorkloadId: "w1", Tail: 7})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range resp.Containers {
		names = append(names, c.Service+"/"+c.Container)
	}
	if want := "api/shop-api-1 broken/shop-broken-1 db/shop-db-1"; strings.Join(names, " ") != want {
		t.Fatalf("containers = %v, want %s", names, want)
	}
	if got := resp.Containers[0].Logs; !strings.Contains(got, "api: panic: no such table") {
		t.Errorf("api logs = %q", got)
	}
	// One container that cannot be read does not hide the others.
	if e := resp.Containers[1].Error; !strings.Contains(e, "no such container") || resp.Containers[1].Logs != "" {
		t.Errorf("broken = %+v", resp.Containers[1])
	}
	for _, c := range recorded(t, calls) {
		if strings.HasPrefix(c, "other ") || strings.HasPrefix(c, "ingressd ") {
			t.Errorf("read a container outside the workload: %q", c)
		}
		if !strings.HasSuffix(c, " 7") {
			t.Errorf("tail not passed: %q", c)
		}
	}
}

func TestGetContainerLogsServiceFilterAndTailLimits(t *testing.T) {
	a, calls := logsAgent(t)
	ctx := context.Background()

	resp, err := a.GetContainerLogs(ctx, &gen.GetContainerLogsRequest{WorkloadId: "w1", Service: "db"})
	if err != nil || len(resp.Containers) != 1 || resp.Containers[0].Service != "db" {
		t.Fatalf("service filter: %+v, %v", resp, err)
	}
	if got := recorded(t, calls); len(got) != 1 || got[0] != "shop-db-1 100" {
		t.Errorf("default tail: %v", got)
	}

	if _, err := a.GetContainerLogs(ctx, &gen.GetContainerLogsRequest{WorkloadId: "w1", Service: "db", Tail: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, calls); got[len(got)-1] != "shop-db-1 5000" {
		t.Errorf("tail not clamped: %v", got)
	}

	if _, err := a.GetContainerLogs(ctx, &gen.GetContainerLogsRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty workload: %v", err)
	}
	// A workload with no container here is an empty answer, not an error.
	resp, err = a.GetContainerLogs(ctx, &gen.GetContainerLogsRequest{WorkloadId: "unknown"})
	if err != nil || len(resp.Containers) != 0 {
		t.Errorf("unknown workload: %+v, %v", resp, err)
	}
}

func TestClipLogsKeepsTheNewestWholeLines(t *testing.T) {
	log := strings.Repeat("old old old\n", 50) + "newest line\n"
	got, truncated := clipLogs(log, 40)
	if !truncated || len(got) > 40 || !strings.HasSuffix(got, "newest line\n") || !strings.HasPrefix(got, "old") {
		t.Errorf("clip = %q truncated=%v", got, truncated)
	}
	if same, cut := clipLogs("short\n", 40); cut || same != "short\n" {
		t.Errorf("short log changed: %q %v", same, cut)
	}
}
