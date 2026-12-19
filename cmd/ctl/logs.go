package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// logsTimeout covers the leader asking each node, up to 20 seconds apiece.
const logsTimeout = 60 * time.Second

func logsCmd(server string, args []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	service := fs.String("service", "", "only this compose service")
	tail := fs.Uint("tail", 100, "lines per container (at most 5000)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl logs [--service NAME] [--tail N] WORKLOAD")
		fmt.Fprintln(os.Stderr, "  WORKLOAD is an ID or a name. Reads the recent output of its containers from the")
		fmt.Fprintln(os.Stderr, "  node that runs them. Needs the admin token: the output is whatever the app printed.")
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
	c, cancel := context.WithTimeout(context.Background(), logsTimeout)
	defer cancel()
	resp, err := client.GetWorkloadLogs(c, &gen.GetWorkloadLogsRequest{Workload: fs.Arg(0), Service: *service, Tail: uint32(*tail)})
	if err != nil {
		die("logs of %s: %v", fs.Arg(0), err)
	}
	if emit(resp) {
		return
	}
	failed := printLogs(os.Stdout, os.Stderr, resp.Containers)
	if failed > 0 && failed == len(resp.Containers) {
		os.Exit(exitError)
	}
}

// printLogs writes each container's output under a header, or alone when there
// is just one. It returns how many containers could not be read.
func printLogs(out, errOut io.Writer, containers []*gen.ContainerLogs) (failed int) {
	for _, l := range containers {
		header := fmt.Sprintf("==> %s (%s on %s) <==", fmtOrDash(l.Service), fmtOrDash(l.Container), fmtOrDash(l.NodeId))
		if l.Error != "" {
			failed++
			fmt.Fprintf(errOut, "%s\nerror: %s\n", header, l.Error)
			continue
		}
		if len(containers) > 1 {
			fmt.Fprintln(out, header)
		}
		if l.Truncated {
			fmt.Fprintln(errOut, "note: older output of "+l.Container+" was dropped to fit; use a smaller --tail")
		}
		fmt.Fprint(out, l.Logs)
		if l.Logs != "" && !strings.HasSuffix(l.Logs, "\n") {
			fmt.Fprintln(out)
		}
	}
	return failed
}
