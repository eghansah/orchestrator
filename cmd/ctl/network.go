package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func networkCmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl network troubleshoot [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "troubleshoot":
		networkTroubleshootCmd(server, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl network: unknown subcommand %q\n\nUsage: ctl network troubleshoot [flags]\n", sub)
		os.Exit(exitUsage)
	}
}

func networkTroubleshootCmd(server string, args []string) {
	fs := flag.NewFlagSet("network troubleshoot", flag.ExitOnError)
	target := fs.String("target", "", "host:port to TCP-dial from inside each of this node's nerdctl networks (omit to only analyze network/subnet setup)")
	out := fs.String("out", "", "also write the report to this file")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl network troubleshoot [--target host:port] [--out file]")
		fmt.Fprintln(os.Stderr, "\nRuns against whichever node --server points at (default: localhost, i.e. the node you're on).")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	conn, client := dial(server)
	defer conn.Close()

	// This can pull an image and run several ephemeral containers in
	// sequence, so it needs more headroom than the usual 10s RPC deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	resp, err := client.RunNetworkTroubleshoot(ctx, &gen.RunNetworkTroubleshootRequest{Target: *target})
	if err != nil {
		die("network troubleshoot: %v", err)
	}

	if emit(resp) {
		return
	}
	fmt.Print(resp.ReportText)
	if resp.LogPath != "" {
		fmt.Printf("\nReport also saved on the node at: %s\n", resp.LogPath)
	}

	if *out != "" {
		if err := os.WriteFile(*out, []byte(resp.ReportText), 0o644); err != nil {
			die("write %s: %v", *out, err)
		}
		fmt.Printf("Report written to %s\n", *out)
	}
}
