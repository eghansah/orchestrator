package nettroubleshoot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/meshd"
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

	if m := r.Mesh; m != nil {
		writeMesh(&b, m)
	}

	if rr := r.Resolvers; rr != nil {
		writeResolvers(&b, rr)
	}

	if p := r.Proxy; p != nil {
		writeProxy(&b, p, r.GeneratedAt)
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
				fmt.Fprintf(&b, " stage=%s error=%s\n", c.FailureStage(), c.Error)
			}
			if c.Resolver != "" || len(c.ResolvedIPs) > 0 || c.DNSError != "" {
				fmt.Fprintf(&b, "        dns: resolver=%s answers=%s", c.Resolver, strings.Join(c.ResolvedIPs, ","))
				if c.DNSError != "" {
					fmt.Fprintf(&b, " error=%s", c.DNSError)
				}
				fmt.Fprintln(&b)
			}
			for _, rt := range c.Routes {
				fmt.Fprintf(&b, "        route: %s\n", rt)
			}
		}
	}

	return b.String()
}

// writeProxy renders proxyd's service listeners. A service whose port is not
// listening answers connections with errors even though its config looks right.
func writeProxy(b *strings.Builder, p *ProxyListeners, now time.Time) {
	fmt.Fprintln(b, "\nSERVICE LISTENERS (proxyd)")
	if p.Error != "" {
		fmt.Fprintf(b, "  cannot read proxyd status: %s\n", p.Error)
		return
	}
	if p.Stale {
		fmt.Fprintf(b, "  proxyd has not reported since %s (pid %d): it is probably not running; check `systemctl status proxyd`\n",
			p.UpdatedAt.Format(time.RFC3339), p.PID)
	}
	if len(p.Listeners) == 0 {
		fmt.Fprintln(b, "  (no service ports configured)")
		return
	}
	for _, l := range p.Listeners {
		if l.Ready {
			fmt.Fprintf(b, "  [OK]   %-22s %-20s -> %s\n", l.Addr, l.Service, strings.Join(l.Backends, ","))
			continue
		}
		fmt.Fprintf(b, "  [FAIL] %-22s %-20s not listening for %s (%d failed binds): %s\n",
			l.Addr, l.Service, now.Sub(l.Since).Round(time.Second), l.Attempts, l.Error)
	}
	if bad := p.NotReady(); len(bad) > 0 {
		fmt.Fprintln(b, "  proxyd retries every 2s; if a port stays down, something else holds it: `ss -ltnp | grep <port>`")
	}
}

// writeResolvers renders each managed container's resolver order.
func writeResolvers(b *strings.Builder, r *ResolverReport) {
	fmt.Fprintln(b, "\nCONTAINER RESOLVERS")
	if r.Expected != "" {
		fmt.Fprintf(b, "  svc.local resolver: %s port %d\n", r.Expected, r.Port)
	}
	if r.Problem != "" {
		fmt.Fprintf(b, "  [FAIL] %s\n", r.Problem)
	}
	if len(r.Containers) == 0 {
		fmt.Fprintln(b, "  (no running managed containers)")
		return
	}
	for _, c := range r.Containers {
		status := "OK"
		if !c.OK {
			status = "FAIL"
		}
		fmt.Fprintf(b, "  [%s] %-28s nameservers=%s search=%s\n", status, c.Container,
			strings.Join(c.Nameservers, ","), strings.Join(c.Search, " "))
		if c.Problem != "" && r.Problem == "" {
			fmt.Fprintf(b, "        %s\n", c.Problem)
		}
	}
}

func writeMesh(b *strings.Builder, m *meshd.Status) {
	check := func(c meshd.Check) string {
		if c.OK {
			return "ok"
		}
		if c.Error == "" {
			return "unknown"
		}
		return "FAIL: " + c.Error
	}
	fmt.Fprintln(b, "\nMESH")
	fmt.Fprintf(b, "  subnet=%s gateway=%s cidr=%s traffic=%s\n", m.Subnet, m.Gateway, m.MeshCIDR, m.Traffic)
	fmt.Fprintf(b, "  network:     %s\n", check(m.Network))
	for _, d := range m.NetworkDrift {
		fmt.Fprintf(b, "    drift: %s\n", d)
	}
	if !m.LastReconcile.IsZero() {
		fmt.Fprintf(b, "  last good network check: %s\n", m.LastReconcile.Format(time.RFC3339))
	}
	if len(m.PendingCompose) > 0 {
		fmt.Fprintf(b, "  migration incomplete; compose projects pending recovery: %s\n", strings.Join(m.PendingCompose, ", "))
	}
	if m.LastError != "" {
		fmt.Fprintf(b, "  last error:  %s\n", m.LastError)
	}
	for _, n := range m.NeedsRecreation {
		fmt.Fprintf(b, "  needs recreation: %s\n", n)
	}
	fmt.Fprintf(b, "  peers:       %d configured of %d other nodes (%s)\n", m.ConfiguredPeers, m.ExpectedPeers, check(m.PeerConfig))
	fmt.Fprintf(b, "  udp forward: %s\n", check(m.UDPForward))
	if m.Router == nil {
		fmt.Fprintln(b, "  router:      status unavailable")
		return
	}
	stale := ""
	if m.RouterStale {
		stale = " (STALE)"
	}
	fmt.Fprintf(b, "  router:      observed %s%s device=%s port=%d\n", m.Router.ObservedAt.Format(time.RFC3339), stale, m.Router.Device, m.Router.ListenPort)
	fmt.Fprintf(b, "  gateway:     %s\n", check(m.Router.Gateway))
	fmt.Fprintf(b, "  dns:         %s\n", check(m.Router.DNS))
	if m.Router.PeerError != "" {
		fmt.Fprintf(b, "  peer apply:  FAIL: %s\n", m.Router.PeerError)
	}
	for _, p := range m.Router.Peers {
		hs := "never"
		if p.LastHandshake != nil {
			hs = p.LastHandshake.Format(time.RFC3339)
		}
		fmt.Fprintf(b, "    peer %s endpoint=%s allowed=%s handshake=%s rx=%d tx=%d\n",
			p.PublicKey, p.Endpoint, strings.Join(p.AllowedIPs, ","), hs, p.RxBytes, p.TxBytes)
	}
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
