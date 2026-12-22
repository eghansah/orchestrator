package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

func nodesCmd(server string, args []string) {
	if len(args) > 0 && args[0] == "rm" {
		removeNodesCmd(server, args[1:])
		return
	}
	fs := flag.NewFlagSet("nodes", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "Usage: ctl nodes\n       ctl nodes rm [--force] NODE_ID...") }
	_ = fs.Parse(args)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.ListNodes(c, &gen.ListNodesRequest{})
	if err != nil {
		die("list nodes: %v", err)
	}
	if emit(resp) {
		return
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tADDRESS\tSTATUS\tCPUS\tMEMORY\tRESERVED\tPROTOCOL")
	sortByName(resp.Nodes, func(n *gen.Node) string { return n.NodeId })
	for _, n := range resp.Nodes {
		cpus, memory, held := "—", "—", "—"
		if r := n.Resources; r != nil && r.CpuCores > 0 {
			cpus = fmt.Sprintf("%d", r.CpuCores)
			if r.MemoryBytes > 0 {
				memory = types.FormatMemory(r.MemoryBytes)
			}
			held = fmt.Sprintf("%s CPU, %s", types.FormatCPUs(r.CpuMillisReserved), types.FormatMemory(r.MemoryBytesReserved))
		}
		protocol := "—" // older than version reporting, or not yet reported
		if n.ProtocolVersion > 0 {
			protocol = fmt.Sprintf("%d", n.ProtocolVersion)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			n.NodeId, n.Address, fmtNodeStatus(n.Status), cpus, memory, held, protocol,
		)
	}
	_ = tw.Flush()
}

func removeNodesCmd(server string, args []string) {
	fs := flag.NewFlagSet("nodes rm", flag.ExitOnError)
	force := fs.Bool("force", false, "remove even though workloads are assigned there; they may end up running twice")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl nodes rm [--force] NODE_ID...")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.RemoveNode(c, &gen.RemoveNodeRequest{NodeIds: fs.Args(), Force: *force})
	if err != nil {
		die("remove node: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "%s", resp.Reason)
	}
	report(resp, "removed %s\n", strings.Join(fs.Args(), ", "))
	fmt.Print(`
Removal stops the node from taking part. It does not erase what the node already
holds, and containers on it keep running. If the node was lost or may be
compromised, also change:
  - the join token (with it, a new certificate can join again) and admin token
  - the OpenBao token or AppRole secret
  - registry passwords, TLS private keys and any secrets it received
`)
}

func drainCmd(server string, args []string) {
	fs := flag.NewFlagSet("drain", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl drain NODE_ID")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "error: NODE_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.DrainNode(c, &gen.DrainNodeRequest{NodeId: fs.Arg(0)})
	if err != nil {
		die("drain node: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "draining %s\n", fs.Arg(0))
}
