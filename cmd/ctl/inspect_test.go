package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"google.golang.org/grpc"
)

func TestPrintInspectionNamesTheFailingService(t *testing.T) {
	in := &gen.WorkloadInspection{
		Id: "s1", Name: "gift-shop", Kind: "stack", Phase: gen.WorkloadPhase_RUNNING, NodeId: "n1", NodeReporting: true,
		Summary: "api exited with code 1 (re-placed 4 times)", RetryReason: "services not running: api (exited 1)", Retries: 4,
		LastError: "automatic port allocation is not implemented\nfor rootless mode", FailedAttempts: 2,
		Services: []*gen.ServiceStatus{
			{Service: "api", Container: "gift-shop-api-1", State: "exited", ExitCode: 1},
			{Service: "db", Container: "gift-shop-db-1", State: "running", Health: "healthy"},
		},
		App: "storefront", ReleaseNumber: 3, ReleaseStatus: "failed", ReleaseError: "health check never passed",
	}
	var out bytes.Buffer
	printInspection(&out, in)
	text := out.String()
	for _, want := range []string{
		"gift-shop (stack)", "problem: api exited with code 1 (re-placed 4 times)",
		"2 failed attempts", "retries: services not running: api (exited 1); re-placed 4 times",
		"api", "exited", "db", "running", "healthy",
		"app:     storefront release 3 (failed): health check never passed", "ctl logs s1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// The exit code shows for the exited service only.
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) >= 4 && f[0] == "api" && (f[2] != "exited" || f[3] != "1") {
			t.Errorf("exit code not shown beside the exited service: %q", line)
		}
		if len(f) >= 4 && f[0] == "db" && f[3] != "—" {
			t.Errorf("a running service shows an exit code: %q", line)
		}
	}
}

func TestPrintInspectionOfAHealthyWorkloadHasNoProblemLine(t *testing.T) {
	var out bytes.Buffer
	printInspection(&out, &gen.WorkloadInspection{Id: "w", Name: "web", Kind: "container", Phase: gen.WorkloadPhase_RUNNING, NodeId: "n1", NodeReporting: true})
	if strings.Contains(out.String(), "problem:") || strings.Contains(out.String(), "ctl logs") {
		t.Errorf("a healthy workload was reported as having a problem:\n%s", out.String())
	}
}

func TestPrintLogsHeadersAndFailures(t *testing.T) {
	var out, errOut bytes.Buffer
	failed := printLogs(&out, &errOut, []*gen.ContainerLogs{
		{Service: "api", Container: "shop-api-1", NodeId: "n1", Logs: "line one\nline two"},
		{Service: "db", Container: "shop-db-1", NodeId: "n1", Error: "no such container"},
		{Service: "web", Container: "shop-web-1", NodeId: "n1", Logs: "x\n", Truncated: true},
	})
	if failed != 1 {
		t.Errorf("failed = %d", failed)
	}
	if want := "==> api (shop-api-1 on n1) <==\nline one\nline two\n==> web (shop-web-1 on n1) <==\nx\n"; out.String() != want {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if !strings.Contains(errOut.String(), "==> db") || !strings.Contains(errOut.String(), "error: no such container") ||
		!strings.Contains(errOut.String(), "older output of shop-web-1 was dropped") {
		t.Errorf("stderr = %q", errOut.String())
	}

	// A single container is printed bare, so it can be piped.
	out.Reset()
	printLogs(&out, &errOut, []*gen.ContainerLogs{{Service: "api", Container: "c", Logs: "only\n"}})
	if out.String() != "only\n" {
		t.Errorf("single container output = %q", out.String())
	}
}

type fakeInspectClient struct {
	gen.ControlServiceClient
	resp *gen.InspectWorkloadResponse
	err  error
}

func (f fakeInspectClient) InspectWorkload(context.Context, *gen.InspectWorkloadRequest, ...grpc.CallOption) (*gen.InspectWorkloadResponse, error) {
	return f.resp, f.err
}

// ctl wait reports the recorded reason, and stays usable when the leader cannot give one.
func TestFailureReason(t *testing.T) {
	ctx := context.Background()
	with := fakeInspectClient{resp: &gen.InspectWorkloadResponse{Workloads: []*gen.WorkloadInspection{{Summary: "failed to start: no space left"}}}}
	if got := failureReason(ctx, with, "w1"); got != "failed to start: no space left" {
		t.Errorf("reason = %q", got)
	}
	if got := failureReason(ctx, fakeInspectClient{err: errors.New("not the leader")}, "w1"); got != "" {
		t.Errorf("an unavailable inspection must not invent a reason: %q", got)
	}
	if got := failureReason(ctx, fakeInspectClient{resp: &gen.InspectWorkloadResponse{}}, "w1"); got != "" {
		t.Errorf("empty inspection: %q", got)
	}
}

// A failed stack update says in --json whether the previous definition is back.
func TestErrorJSONCarriesRollbackDetails(t *testing.T) {
	var got struct {
		Error map[string]any `json:"error"`
	}
	raw := errorJSON(exitFailed, "update of workload w1 failed: boom", map[string]any{"workload_id": "w1", "rolled_back": true})
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Error["code"] != "failed" || got.Error["rolled_back"] != true || got.Error["workload_id"] != "w1" || got.Error["message"] == "" {
		t.Errorf("error = %v", got.Error)
	}
	var plain struct {
		Error map[string]any `json:"error"`
	}
	_ = json.Unmarshal(errorJSON(exitRejected, "no", nil), &plain)
	if _, has := plain.Error["rolled_back"]; has || len(plain.Error) != 2 {
		t.Errorf("an ordinary error gained fields: %v", plain.Error)
	}
}
