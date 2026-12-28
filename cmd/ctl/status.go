package main

import (
	"fmt"
	"os"
	"text/tabwriter"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func statusCmd(server string, _ []string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.GetClusterState(c, &gen.GetClusterStateRequest{})
	if err != nil {
		die("get cluster state: %v", err)
	}
	if emit(resp) {
		return
	}

	fmt.Printf("Leader: %s\n\n", fmtOrDash(resp.LeaderId))

	if len(resp.Problems) > 0 {
		fmt.Println("!! NEEDS ATTENTION")
		for _, p := range resp.Problems {
			fmt.Println("   " + p)
		}
		fmt.Println()
	}

	fmt.Println("NODES")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tADDRESS\tSTATUS\tCPUS")
	sortByName(resp.Nodes, func(n *gen.Node) string { return n.NodeId })
	for _, n := range resp.Nodes {
		cpus := "—"
		if n.Resources != nil && n.Resources.CpuCores > 0 {
			cpus = fmt.Sprintf("%d", n.Resources.CpuCores)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			n.NodeId, n.Address, fmtNodeStatus(n.Status), cpus,
		)
	}
	_ = tw.Flush()

	fmt.Println()
	fmt.Println("WORKLOADS")
	tw2 := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw2, "ID\tNODE\tPHASE\tKIND\tNAME\tAGE")
	sortByName(resp.Workloads, func(wl *gen.Workload) string { _, name := workloadLabel(wl); return name })
	for _, wl := range resp.Workloads {
		kind, name := workloadLabel(wl)
		fmt.Fprintf(tw2, "%s\t%s\t%s\t%s\t%s\t%s\n",
			wl.Id,
			fmtOrDash(wl.NodeId),
			fmtPhase(wl.Phase),
			kind,
			name,
			fmtAge(wl.CreatedAt),
		)
	}
	_ = tw2.Flush()
}
