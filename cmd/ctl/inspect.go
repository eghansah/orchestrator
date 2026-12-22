package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

func inspectCmd(server string, args []string) {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl inspect WORKLOAD")
		fmt.Fprintln(os.Stderr, "  WORKLOAD is an ID or a name. Shows why it is not running: the last placement")
		fmt.Fprintln(os.Stderr, "  error, each service's state and exit code, an app's release and health check.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "error: exactly one WORKLOAD is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.InspectWorkload(c, &gen.InspectWorkloadRequest{Workload: fs.Arg(0)})
	if err != nil {
		die("inspect %s: %v", fs.Arg(0), err)
	}
	if emit(resp) {
		return
	}
	for i, in := range resp.Workloads {
		if i > 0 {
			fmt.Println()
		}
		printInspection(os.Stdout, in)
	}
}

func printInspection(out io.Writer, in *gen.WorkloadInspection) {
	fmt.Fprintf(out, "%s (%s)  %s\n", in.Name, in.Kind, in.Id)
	fmt.Fprintf(out, "  phase:   %s on node %s, created %s ago\n", fmtPhase(in.Phase), fmtOrDash(in.NodeId), fmtAge(in.CreatedAt))
	if need := (types.Resources{CPUMillis: uint64(in.CpuMillis), MemoryBytes: in.MemoryBytes}); !need.IsZero() {
		fmt.Fprintf(out, "  limits:  %s per instance\n", need)
	}
	if in.DrainBlocked != "" {
		fmt.Fprintf(out, "  drain:   not moved off %s: %s\n", in.NodeId, in.DrainBlocked)
	}
	if in.Summary != "" {
		fmt.Fprintf(out, "  problem: %s\n", in.Summary)
	}
	if in.LastError != "" {
		fmt.Fprintf(out, "  last placement error (%s ago, %d failed attempts):\n    %s\n",
			fmtAge(in.LastErrorAt), in.FailedAttempts, strings.ReplaceAll(strings.TrimSpace(in.LastError), "\n", "\n    "))
	}
	if in.RetryReason != "" {
		fmt.Fprintf(out, "  retries: %s; re-placed %d times, last %s ago\n", in.RetryReason, in.Retries, fmtAge(in.RetryAt))
	}
	if in.NodeId != "" {
		state := "reporting"
		if !in.NodeReporting {
			state = "silent"
		}
		fmt.Fprintf(out, "  node:    %s %s (last report %s ago)\n", in.NodeId, state, fmtAge(in.NodeReportedAt))
	}
	if in.App != "" {
		line := fmt.Sprintf("  app:     %s release %d", in.App, in.ReleaseNumber)
		if in.ReleaseStatus != "" {
			line += " (" + in.ReleaseStatus + ")"
		}
		if in.ReleaseError != "" {
			line += ": " + in.ReleaseError
		}
		fmt.Fprintln(out, line)
	}
	if len(in.Services) > 0 {
		tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "  SERVICE\tCONTAINER\tSTATE\tEXIT\tHEALTH")
		for _, s := range in.Services {
			exit := "—"
			if s.State == "exited" {
				exit = fmt.Sprint(s.ExitCode)
			}
			health := fmtOrDash(s.Health)
			if s.HealthDetail != "" {
				health += ": " + s.HealthDetail
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", s.Service, s.Container, fmtOrDash(s.State), exit, health)
		}
		_ = tw.Flush()
	}
	if in.Summary != "" || in.LastError != "" {
		fmt.Fprintf(out, "  logs:    ctl logs %s\n", in.Id)
	}
}

// failureReason is the leader's account of why a workload is not running, or
// "" when it has none or cannot be asked. It adds detail to a failure that has
// already been decided, so its own errors are not reported.
func failureReason(ctx context.Context, client gen.ControlServiceClient, id string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := client.InspectWorkload(ctx, &gen.InspectWorkloadRequest{Workload: id})
	if err != nil || len(resp.Workloads) == 0 {
		return ""
	}
	return resp.Workloads[0].Summary
}
