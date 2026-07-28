package nettroubleshoot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// String renders the report as plain text, used both for ctl's stdout output
// and as the body of the persisted log file (WriteLog).
func (r *Report) String() string {
	var b strings.Builder

	fmt.Fprintf(&b, "Network troubleshoot report — %s\n\n", r.GeneratedAt.Format(time.RFC3339))

	fmt.Fprintln(&b, "NETWORKS")
	if len(r.Networks) == 0 {
		fmt.Fprintln(&b, "  (none found)")
	}
	for _, n := range r.Networks {
		fmt.Fprintf(&b, "  %-12s subnet=%-18s gateway=%-15s bridge=%-18s internal=%v\n",
			n.Name, n.Subnet, n.Gateway, n.BridgeDevice, n.Internal)
	}

	fmt.Fprintln(&b)
	if len(r.Overlaps) == 0 {
		fmt.Fprintln(&b, "No subnet collisions found between nerdctl networks and this node's real network interfaces.")
	} else {
		fmt.Fprintln(&b, "SUBNET COLLISIONS (likely cause of broken external connectivity)")
		for _, o := range r.Overlaps {
			fmt.Fprintf(&b, "  network %q (%s) overlaps this node's interface %q (%s)\n",
				o.Network, o.NetworkSubnet, o.Interface, o.InterfaceCIDR)
		}
	}

	if len(r.ConnTests) > 0 {
		fmt.Fprintln(&b, "\nCONNECTIVITY TESTS")
		for _, c := range r.ConnTests {
			status := "FAIL"
			if c.Success {
				status = "OK"
			}
			fmt.Fprintf(&b, "  [%s] %-20s -> %-22s", status, strings.Join(c.Networks, "+"), c.Target)
			if c.Success {
				fmt.Fprintf(&b, " (%dms)\n", c.LatencyMs)
			} else {
				fmt.Fprintf(&b, " error=%s\n", c.Error)
			}
			for _, rt := range c.Routes {
				fmt.Fprintf(&b, "        route: %s\n", rt)
			}
		}
	}

	return b.String()
}

// WriteLog persists the report under <dataDir>/system/troubleshoot-<ts>.log
// and returns the path written, so there's a durable artifact even if the
// caller's terminal/browser session is gone.
func (r *Report) WriteLog(dataDir string) (string, error) {
	dir := filepath.Join(dataDir, "system")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("troubleshoot-%s.log", r.GeneratedAt.Format("20060102-150405")))
	if err := os.WriteFile(path, []byte(r.String()), 0o600); err != nil {
		return "", err
	}
	return path, nil
}
