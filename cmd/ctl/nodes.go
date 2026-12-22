package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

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
	wait := fs.Bool("wait", false, "return only once the node's workloads are running elsewhere")
	timeout := fs.Duration("timeout", defaultWaitTimeout, "how long --wait allows")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl drain [--wait] NODE_ID")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(exitUsage)
	}
	node := fs.Arg(0)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := submitCtx(*wait, *timeout)
	defer cancel()

	// Taken before the drain, so that --wait follows everything that was there.
	var was []string
	if *wait {
		var err error
		if was, err = onNode(c, client, node); err != nil {
			die("list workloads: %v", err)
		}
	}
	resp, err := client.DrainNode(c, &gen.DrainNodeRequest{NodeId: node})
	if err != nil {
		die("drain node: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	if !*wait {
		report(resp, "draining %s\n", node)
		return
	}
	if left := waitForDrain(c, client, node, was, waitPoll); len(left) > 0 {
		failDetails = map[string]any{"remaining": left}
		fail(exitWaiting, "node %s is draining, but these have not moved or are not running yet: %s. See: ctl inspect ID",
			node, strings.Join(left, ", "))
	}
	report(resp, "drained %s\n", node)
}

// onNode lists the workloads assigned to node that are meant to be running.
func onNode(ctx context.Context, client gen.ControlServiceClient, node string) ([]string, error) {
	resp, err := client.ListWorkloads(ctx, &gen.ListWorkloadsRequest{})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, wl := range resp.Workloads {
		if wl.NodeId == node && wl.Phase != gen.WorkloadPhase_STOPPED {
			ids = append(ids, wl.Id)
		}
	}
	return ids, nil
}

// waitForDrain polls until nothing is left on node and all of was is running
// again, or ctx ends, and returns what is still outstanding. Why something
// stays is printed as soon as the leader says.
func waitForDrain(ctx context.Context, client gen.ControlServiceClient, node string, was []string, poll time.Duration) []string {
	left := was
	told := map[string]string{}
	for {
		resp, err := client.ListWorkloads(ctx, &gen.ListWorkloadsRequest{})
		if err == nil {
			var now []string
			for _, wl := range resp.Workloads {
				switch {
				case wl.Phase == gen.WorkloadPhase_STOPPED:
				case wl.NodeId == node:
					now = append(now, wl.Id)
					if in, err := client.InspectWorkload(ctx, &gen.InspectWorkloadRequest{Workload: wl.Id}); err == nil && len(in.Workloads) > 0 {
						if why := in.Workloads[0].DrainBlocked; why != "" && why != told[wl.Id] {
							told[wl.Id] = why
							fmt.Fprintf(os.Stderr, "%s stays for now: %s\n", wl.Id, why)
						}
					}
				case slices.Contains(was, wl.Id) && wl.Phase != gen.WorkloadPhase_RUNNING:
					now = append(now, wl.Id)
				}
			}
			if left = now; len(left) == 0 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return left
		case <-time.After(poll):
		}
	}
}

func undrainCmd(server string, args []string) {
	fs := flag.NewFlagSet("undrain", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "Usage: ctl undrain NODE_ID") }
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(exitUsage)
	}
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.UndrainNode(c, &gen.UndrainNodeRequest{NodeId: fs.Arg(0)})
	if err != nil {
		die("undrain node: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "%s takes workloads again\n", fs.Arg(0))
}
