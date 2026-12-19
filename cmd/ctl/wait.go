package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

const (
	defaultWaitTimeout = 5 * time.Minute
	waitPoll           = time.Second
)

var (
	errWorkloadFailed = errors.New("workload failed")
	errWorkloadGone   = errors.New("workload not found")
)

func waitFlags(fs *flag.FlagSet) (*bool, *time.Duration) {
	return fs.Bool("wait", false, "return only once the workload is running (or has failed)"),
		fs.Duration("timeout", defaultWaitTimeout, "how long --wait allows, including image pulls")
}

// submitCtx bounds a submission. The server places a workload before replying,
// so a waiting caller allows the whole timeout for the call itself.
func submitCtx(wait bool, timeout time.Duration) (context.Context, context.CancelFunc) {
	if !wait {
		return reqCtx()
	}
	return context.WithTimeout(context.Background(), timeout)
}

func finishSubmit(ctx context.Context, client gen.ControlServiceClient, resp *gen.SubmitResponse, wait bool) {
	if !resp.Accepted {
		code, msg := submitFailure(resp)
		if resp.WorkloadId != "" {
			failDetails = map[string]any{"workload_id": resp.WorkloadId, "rolled_back": resp.RolledBack}
		}
		fail(code, "%s", msg)
	}
	if !wait {
		if !emit(resp) {
			fmt.Println(resp.WorkloadId)
		}
		return
	}
	// Printed first so the ID is not lost if the wait fails.
	fmt.Fprintln(os.Stderr, "submitted "+resp.WorkloadId)
	reportWait(ctx, client, resp.WorkloadId)
}

// submitFailure explains a refused submission. With a workload ID the workload
// was stored and could not be started, which is not the same as being refused.
func submitFailure(resp *gen.SubmitResponse) (int, string) {
	if resp.WorkloadId == "" {
		return exitRejected, "rejected: " + resp.Reason
	}
	if resp.RolledBack || strings.HasPrefix(resp.Reason, "update failed:") || strings.Contains(resp.Reason, "the previous definition is unchanged") {
		return exitFailed, fmt.Sprintf("update of workload %s failed: %s", resp.WorkloadId, strings.TrimPrefix(resp.Reason, "update failed: "))
	}
	return exitFailed, fmt.Sprintf("workload %s was created but could not be started; the cluster keeps retrying it until you remove it: %s", resp.WorkloadId, resp.Reason)
}

// waitForWorkload polls until the workload is running or has failed. "Running"
// means its containers were started; no health check is involved. The last
// seen workload is returned with any error.
func waitForWorkload(ctx context.Context, client gen.ControlServiceClient, id string, poll time.Duration) (*gen.Workload, error) {
	var last *gen.Workload
	for {
		resp, err := client.ListWorkloads(ctx, &gen.ListWorkloadsRequest{})
		if err != nil {
			if ctx.Err() != nil {
				return last, ctx.Err()
			}
			if exitCodeFor(err) != exitRetryable {
				return last, err
			}
		} else {
			var found *gen.Workload
			for _, wl := range resp.Workloads {
				if wl.Id == id {
					found = wl
				}
			}
			if found == nil {
				return last, errWorkloadGone
			}
			last = found
			switch found.Phase {
			case gen.WorkloadPhase_RUNNING:
				return found, nil
			case gen.WorkloadPhase_FAILED:
				return found, errWorkloadFailed
			}
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func reportWait(ctx context.Context, client gen.ControlServiceClient, id string) {
	wl, err := waitForWorkload(ctx, client, id, waitPoll)
	switch {
	case err == nil:
		if !emit(wl) {
			fmt.Println(id)
		}
	case errors.Is(err, errWorkloadFailed):
		reason := failureReason(ctx, client, id)
		if reason == "" {
			reason = "no reason is on record"
		}
		fail(exitFailed, "workload %s failed on node %q: %s; the cluster will keep retrying it until you remove it. See: ctl inspect %s, ctl logs %s", id, wl.NodeId, reason, id, id)
	case errors.Is(err, errWorkloadGone):
		fail(exitNotFound, "workload %s not found", id)
	case errors.Is(err, context.DeadlineExceeded):
		fail(exitWaiting, "workload %s is still not running (phase %s)", id, fmtPhase(wl.GetPhase()))
	default:
		die("wait for %s: %v", id, err)
	}
}

func waitCmd(server string, args []string) {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	timeout := fs.Duration("timeout", defaultWaitTimeout, "how long to wait")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl wait [--timeout 5m] WORKLOAD_ID")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(exitUsage)
	}
	conn, client := dial(server)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	reportWait(ctx, client, fs.Arg(0))
}
