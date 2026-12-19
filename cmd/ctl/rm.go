package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func rmCmd(server string, args []string) {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	keepVolumes := fs.Bool("keep-volumes", false, "keep the anonymous volumes of the removed containers (by default they are deleted with the workload; named volumes are never deleted)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl rm [--keep-volumes] WORKLOAD_ID [WORKLOAD_ID...]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "error: at least one WORKLOAD_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()

	exitCode := 0
	for _, id := range fs.Args() {
		// Teardown can outlive the normal 10-second RPC deadline while nerdctl
		// releases the stack network and its port bindings.
		c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		resp, err := client.RemoveWorkload(c, &gen.RemoveWorkloadRequest{WorkloadId: id, KeepVolumes: *keepVolumes})
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", id, err)
			exitCode = exitCodeFor(err)
			continue
		}
		if !resp.Accepted {
			fmt.Fprintf(os.Stderr, "%s: rejected: %s\n", id, resp.Reason)
			exitCode = exitRejected
			continue
		}
		if jsonOutput {
			fmt.Printf("{\"removed\":%q}\n", id)
		} else {
			fmt.Println(id)
		}
	}
	os.Exit(exitCode)
}
