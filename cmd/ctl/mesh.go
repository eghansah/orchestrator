package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

type meshNodeInfo struct {
	ID        string `json:"id"`
	Subnet    string `json:"subnet"`
	Addr      string `json:"addr"`
	NewSubnet string `json:"new_subnet"`
	NewAddr   string `json:"new_addr"`
	Self      bool   `json:"self"`
}

type meshCIDRInfo struct {
	CIDR      string         `json:"cidr"`
	Default   string         `json:"default"`
	Capacity  int            `json:"capacity"`
	Requested string         `json:"requested"`
	Changed   bool           `json:"changed"`
	DryRun    bool           `json:"dry_run"`
	Nodes     []meshNodeInfo `json:"nodes"`
}

type meshStatusInfo struct {
	Node     string `json:"node"`
	Enabled  bool   `json:"enabled"`
	Subnet   string `json:"subnet"`
	Gateway  string `json:"gateway"`
	MeshCIDR string `json:"mesh_cidr"`
	Network  struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	} `json:"network"`
	NetworkDrift    []string `json:"network_drift"`
	PendingCompose  []string `json:"pending_compose"`
	LastError       string   `json:"last_error"`
	ExpectedPeers   int      `json:"expected_peers"`
	ConfiguredPeers int      `json:"configured_peers"`
	Traffic         string   `json:"traffic"`
}

func meshCmd(webBase string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl mesh <cidr|set-cidr RANGE|status> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "cidr":
		meshShowCmd(webBase)
	case "set-cidr":
		meshSetCmd(webBase, rest)
	case "status":
		meshStatusCmd(webBase)
	default:
		fmt.Fprintf(os.Stderr, "ctl mesh: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func meshShowCmd(webBase string) {
	raw, err := webGet(webBase, "/api/mesh/cidr")
	if err != nil {
		fail(exitError, "mesh range: %v", err)
	}
	if jsonOutput {
		fmt.Println(strings.TrimSpace(string(raw)))
		return
	}
	var info meshCIDRInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		die("decode mesh range: %v", err)
	}
	fmt.Printf("Mesh range: %s (holds %d nodes; a new cluster starts on %s)\n", info.CIDR, info.Capacity, info.Default)
	printMeshNodes(info.Nodes, false)
}

func printMeshNodes(nodes []meshNodeInfo, moves bool) {
	if len(nodes) == 0 {
		fmt.Println("No node has a mesh subnet.")
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	if moves {
		fmt.Fprintln(tw, "NODE\tNOW\tNEW")
	} else {
		fmt.Fprintln(tw, "NODE\tSUBNET\tADDRESS")
	}
	for _, n := range nodes {
		name := n.ID
		if n.Self {
			name += " (this node)"
		}
		if moves {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", name, n.Subnet, n.NewSubnet)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", name, n.Subnet, n.Addr)
		}
	}
	_ = tw.Flush()
}

// meshSetCmd shows what moving the cluster onto a new mesh range would do, and
// does it only with --yes: every node with a mesh subnet is renumbered, and the
// workloads attached to each node's mesh network are removed and placed again.
func meshSetCmd(webBase string, args []string) {
	fs := flag.NewFlagSet("mesh set-cidr", flag.ExitOnError)
	yes := fs.Bool("yes", false, "really move the cluster; without it the command only shows the plan")
	wait := fs.Bool("wait", false, "return only once the node you are connected to has moved its mesh network")
	timeout := fs.Duration("timeout", defaultWaitTimeout, "how long --wait allows")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl mesh set-cidr RANGE [--yes] [--wait] [--timeout 5m]\n\nMoves the whole cluster onto RANGE. Without --yes it only shows the plan.")
		fs.PrintDefaults()
	}
	rng, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if rng == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}

	// The plan is always asked for first: it runs every check without changing anything.
	plan := askMesh(webBase, rng, true)
	if plan.CIDR == plan.Requested {
		report(nil, "the mesh range is already %s\n", plan.CIDR)
		return
	}
	if !*yes {
		if jsonOutput {
			printJSON(plan)
		} else {
			fmt.Printf("Moving the mesh range from %s to %s:\n", plan.CIDR, plan.Requested)
			printMeshNodes(plan.Nodes, true)
		}
		fail(exitUsage, "nothing changed. Every node above gets a new subnet, and the workloads on each node's mesh network are removed and placed again. Run again with --yes to do it")
	}

	done := askMesh(webBase, rng, false)
	if !*wait {
		if jsonOutput {
			printJSON(done)
			return
		}
		fmt.Printf("Mesh range is now %s. Each node moves its own mesh network; follow it with ctl mesh status on each node, or use --wait.\n", done.Requested)
		return
	}
	var want string
	for _, n := range done.Nodes {
		if n.Self {
			want = n.NewSubnet
		}
	}
	if want == "" {
		fail(exitUsage, "the mesh range is now %s, but the node ctl is connected to has no mesh subnet, so there is nothing to wait for here; check the nodes with ctl --server NODE mesh status", done.Requested)
	}
	st := waitMeshMoved(webBase, want, *timeout)
	if jsonOutput {
		printJSON(map[string]any{"changed": true, "requested": done.Requested, "status": st})
		return
	}
	fmt.Printf("Mesh range is now %s; this node's mesh network is on %s.\n", done.Requested, st.Subnet)
}

func askMesh(webBase, cidr string, dry bool) meshCIDRInfo {
	raw := postJSON(webBase, "/api/mesh/cidr", map[string]any{"cidr": cidr, "dry_run": dry})
	var info meshCIDRInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		die("decode mesh range: %v", err)
	}
	return info
}

func getMeshStatus(webBase string) (meshStatusInfo, error) {
	var st meshStatusInfo
	raw, err := webGet(webBase, "/api/mesh/status")
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(raw, &st)
}

// waitMeshMoved polls this node's status until its mesh network is on subnet
// and healthy, with nothing left to recover, or the timeout passes.
func waitMeshMoved(webBase, subnet string, timeout time.Duration) meshStatusInfo {
	deadline := time.Now().Add(timeout)
	var last meshStatusInfo
	for {
		st, err := getMeshStatus(webBase)
		if err == nil {
			last = st
			if st.Subnet == subnet && st.Network.OK && len(st.NetworkDrift) == 0 && len(st.PendingCompose) == 0 {
				return st
			}
		}
		if time.Now().After(deadline) {
			why := last.LastError
			if why == "" {
				why = last.Network.Error
			}
			if why == "" {
				why = "its mesh network is not on the new subnet yet"
			}
			fail(exitWaiting, "the mesh range was changed, but this node has not finished moving to %s within %s: %s", subnet, timeout, why)
		}
		time.Sleep(waitPoll)
	}
}

func meshStatusCmd(webBase string) {
	st, err := getMeshStatus(webBase)
	if err != nil {
		fail(exitError, "mesh status: %v", err)
	}
	if jsonOutput {
		printJSON(st)
		return
	}
	if !st.Enabled {
		fmt.Printf("%s: the mesh is not enabled on this node.\n", st.Node)
		return
	}
	ok := "ok"
	if !st.Network.OK {
		ok = "NOT ok: " + st.Network.Error
	}
	fmt.Printf("%s\n  range    %s\n  subnet   %s (gateway %s)\n  network  %s\n  peers    %d of %d configured, traffic %s\n",
		st.Node, st.MeshCIDR, st.Subnet, st.Gateway, ok, st.ConfiguredPeers, st.ExpectedPeers, st.Traffic)
	if len(st.NetworkDrift) > 0 {
		fmt.Printf("  drift    %s\n", strings.Join(st.NetworkDrift, "; "))
	}
	if len(st.PendingCompose) > 0 {
		fmt.Printf("  moving   stacks still being brought back: %s\n", strings.Join(st.PendingCompose, ", "))
	}
	if st.LastError != "" {
		fmt.Printf("  error    %s\n", st.LastError)
	}
}
