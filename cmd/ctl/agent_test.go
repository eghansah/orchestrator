package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// fakeControl answers the few calls these tests make.
type fakeControl struct {
	gen.ControlServiceClient
	phases    []gen.WorkloadPhase // returned in turn, the last one repeating
	listErr   []error
	submitted []*gen.ContainerSpec
}

func (f *fakeControl) ListWorkloads(context.Context, *gen.ListWorkloadsRequest, ...grpc.CallOption) (*gen.ListWorkloadsResponse, error) {
	if len(f.listErr) > 0 {
		err := f.listErr[0]
		f.listErr = f.listErr[1:]
		return nil, err
	}
	if len(f.phases) == 0 {
		return &gen.ListWorkloadsResponse{}, nil
	}
	phase := f.phases[0]
	if len(f.phases) > 1 {
		f.phases = f.phases[1:]
	}
	return &gen.ListWorkloadsResponse{Workloads: []*gen.Workload{{Id: "w1", Phase: phase}}}, nil
}

func (f *fakeControl) SubmitContainer(_ context.Context, r *gen.SubmitContainerRequest, _ ...grpc.CallOption) (*gen.SubmitResponse, error) {
	f.submitted = append(f.submitted, r.Spec)
	return &gen.SubmitResponse{WorkloadId: "w1", Accepted: true}, nil
}

func TestWaitForWorkload(t *testing.T) {
	const p, r, failed = gen.WorkloadPhase_PENDING, gen.WorkloadPhase_RUNNING, gen.WorkloadPhase_FAILED
	wait := func(f *fakeControl) error {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := waitForWorkload(ctx, f, "w1", time.Millisecond)
		return err
	}
	// A leader election during the wait is ridden out.
	if err := wait(&fakeControl{phases: []gen.WorkloadPhase{p, p, r}, listErr: []error{status.Error(codes.Unavailable, "x")}}); err != nil {
		t.Errorf("running: %v", err)
	}
	if err := wait(&fakeControl{phases: []gen.WorkloadPhase{p, failed}}); !errors.Is(err, errWorkloadFailed) {
		t.Errorf("failed: %v", err)
	}
	if err := wait(&fakeControl{phases: []gen.WorkloadPhase{p}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stuck: %v", err)
	}
	if err := wait(&fakeControl{}); !errors.Is(err, errWorkloadGone) {
		t.Errorf("gone: %v", err)
	}
	if err := wait(&fakeControl{listErr: []error{status.Error(codes.Unauthenticated, "no")}}); exitCodeFor(err) != exitAuth {
		t.Errorf("auth: %v", err)
	}
}

func TestExitCodes(t *testing.T) {
	for err, want := range map[error]int{
		status.Error(codes.PermissionDenied, "read-only"):        exitAuth,
		status.Error(codes.NotFound, "x"):                        exitNotFound,
		status.Error(codes.AlreadyExists, "x"):                   exitRejected,
		status.Error(codes.FailedPrecondition, "not the leader"): exitRetryable,
		status.Error(codes.FailedPrecondition, "node is older"):  exitRejected,
		status.Error(codes.Unavailable, "x"):                     exitRetryable,
		errors.New("plain"):                                      exitError,
	} {
		if got := exitCodeFor(err); got != want {
			t.Errorf("%v = %d, want %d", err, got, want)
		}
	}
}

func TestStripJSONFlagLeavesContainerCommandsAlone(t *testing.T) {
	defer func() { jsonOutput = false }()
	if got := stripJSONFlag("run", []string{"img", "tool", "--json"}); len(got) != 3 || jsonOutput {
		t.Fatalf("run args changed: %v", got)
	}
	if got := stripJSONFlag("ps", []string{"--json"}); len(got) != 0 || !jsonOutput {
		t.Fatalf("ps --json not recognised: %v", got)
	}
}

func mcpExchange(t *testing.T, f *fakeControl, writes bool, lines ...string) []map[string]any {
	t.Helper()
	var out strings.Builder
	if err := serveMCP(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, f, mcpTools(writes)); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q", line)
		}
		replies = append(replies, m)
	}
	return replies
}

func TestMCPWritesAreOptIn(t *testing.T) {
	const call = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_container","arguments":{"name":"web","image":"nginx","ports":[80]}}}`
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	const notify = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

	f := &fakeControl{}
	replies := mcpExchange(t, f, false, initialize, notify, call)
	if len(replies) != 2 || replies[1]["error"] == nil || len(f.submitted) != 0 {
		t.Fatalf("write tool available without --allow-writes: %v", replies)
	}
	for _, tool := range mcpTools(false) {
		if tool.writes {
			t.Errorf("%s changes the cluster but is offered read-only", tool.Name)
		}
	}

	replies = mcpExchange(t, f, true, call)
	if len(f.submitted) != 1 || f.submitted[0].Ports[0].ContainerPort != 80 || replies[0]["result"].(map[string]any)["isError"] != false {
		t.Fatalf("run_container: %v %v", replies, f.submitted)
	}

	// Host access cannot be slipped in through extra arguments.
	replies = mcpExchange(t, f, true, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run_container","arguments":{"name":"x","image":"a","volumes":["/:/host"]}}}`)
	if len(f.submitted) != 1 || replies[0]["result"].(map[string]any)["isError"] != true {
		t.Fatalf("unknown argument accepted: %v", replies)
	}
}

func TestSubmitFailureSaysWhetherTheWorkloadRemains(t *testing.T) {
	if code, _ := submitFailure(&gen.SubmitResponse{Reason: "no healthy node"}); code != exitRejected {
		t.Errorf("refused = %d", code)
	}
	code, msg := submitFailure(&gen.SubmitResponse{WorkloadId: "w1", Reason: "pull failed"})
	if code != exitFailed || !strings.Contains(msg, "w1") {
		t.Errorf("stored but failed = %d %q", code, msg)
	}
}
