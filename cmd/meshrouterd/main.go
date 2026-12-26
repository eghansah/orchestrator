// meshrouterd is the managed WireGuard router container for the orchestrator
// mesh overlay (step 4b). It runs inside the rootless RootlessKit network
// namespace (via `nerdctl run --network ns:<path>`) so it shares the mesh0
// bridge. It creates wg0, installs the mesh CIDR route, and keeps the peer set
// in sync by mtime-polling a peers.conf file written atomically by meshd.
//
// See docs/mesh-wg-router.md for design rationale.
//
//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	wgtun "golang.zx2c4.com/wireguard/tun"

	"github.com/eghansah/orchestrator/internal/discovery"
	"github.com/eghansah/orchestrator/internal/meshd"
)

const pollInterval = 2 * time.Second

func main() {
	var (
		meshAddr       = flag.String("mesh-addr", "", "node's own mesh gateway IP (e.g. 100.64.3.1); used for logging/validation")
		meshCIDR       = flag.String("mesh-cidr", "100.64.0.0/10", "full mesh CIDR; route added via wg0")
		meshSubnet     = flag.String("mesh-subnet", "", "this node's mesh /24 (e.g. 100.64.3.0/24); prefix length for --mesh-addr on the bridge device")
		meshBridgeDev  = flag.String("mesh-bridge-dev", "", "host mesh0 bridge device name (e.g. br-xxxxxxxxxxxx); gateway address is assigned onto it")
		listenPort     = flag.Int("listen-port", 51820, "WireGuard UDP listen port (≥1024, host-forwarded by rootlesskit)")
		peersConf      = flag.String("config", "/data/mesh/peers.conf", "path to peers.conf; mtime-polled for peer updates")
		privateKeyFile = flag.String("private-key-file", "/data/mesh/private.key", "path to base64 WireGuard private key file")
		tunName        = flag.String("tun", "wg0", "TUN interface name")
		mtu            = flag.Int("mtu", meshd.DefaultMTU, "TUN MTU (default 1380, safe for 1500-byte underlay)")
		roaming        = flag.Bool("roaming", false, "take a peer's address from the packets it sends, not only the configured endpoint")
		dnsConfig      = flag.String("dns-config", "", "proxy config.json for DNS on the mesh gateway's port 53 (empty disables)")
	)
	flag.Parse()

	if *meshAddr == "" {
		fmt.Fprintln(os.Stderr, "usage: meshrouterd --mesh-addr <ip> [options]")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	st := newStatusRecorder(filepath.Join(filepath.Dir(*peersConf), meshd.RouterStatusFile), *tunName, *meshAddr, *listenPort)
	if *dnsConfig != "" {
		go discovery.ServeConfig(ctx, net.JoinHostPort(*meshAddr, "53"), *dnsConfig, st.setDNS)
	} else {
		st.setDNS(errors.New("gateway DNS not configured (--dns-config empty)"))
	}

	if err := run(ctx, st, *tunName, *meshAddr, *meshCIDR, *meshSubnet, *meshBridgeDev, *listenPort, *mtu, *privateKeyFile, *peersConf, *roaming); err != nil {
		slog.Error("meshrouterd fatal", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, st *statusRecorder, tunName, meshAddr, meshCIDR, meshSubnet, meshBridgeDev string, listenPort, mtu int, privKeyPath, peersPath string, roaming bool) error {
	// Enable IP forwarding so the kernel forwards packets between mesh0 and wg0
	// inside this netns. This sysctl is namespaced; no host-root required.
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
		slog.Warn("could not enable ip_forward (may already be on)", "err", err)
	}

	// mesh0 is created --internal (see EnsureMeshNetwork) so nerdctl doesn't
	// auto-assign the gateway address onto its bridge device — that would also
	// bring back the competing default route --internal exists to avoid. We
	// assign the gateway address ourselves instead, since we already have
	// namespaced NET_ADMIN in this netns and mesh0 lives here alongside wg0.
	// This runs as a maintain loop rather than a one-shot: CNI only creates
	// the bridge device when the first container attaches to the network, so
	// it may not exist yet at startup, and a later mesh-network rebuild tears
	// the device (and its address) down while this daemon keeps running.
	if meshBridgeDev != "" && meshSubnet != "" {
		go maintainGatewayAddress(ctx, meshBridgeDev, meshAddr, meshSubnet, st.setGateway)
	} else {
		slog.Warn("mesh-bridge-dev/mesh-subnet not set; skipping gateway address assignment (cross-node mesh routing will not work)")
		st.setGateway(errors.New("mesh-bridge-dev/mesh-subnet not set"))
	}

	// Load the node's WireGuard private key.
	raw, err := os.ReadFile(privKeyPath)
	if err != nil {
		return fmt.Errorf("read private key %s: %w", privKeyPath, err)
	}
	priv, err := meshd.ParseKey(strings.TrimSpace(string(raw)))
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}

	// Create the TUN interface (requires /dev/net/tun and NET_ADMIN cap).
	tunDev, err := wgtun.CreateTUN(tunName, mtu)
	if err != nil {
		return fmt.Errorf("create TUN %s: %w", tunName, err)
	}
	defer tunDev.Close()

	// Bring the interface up and install the mesh CIDR route.
	if err := setupInterface(tunName, meshCIDR); err != nil {
		return fmt.Errorf("setup interface: %w", err)
	}

	// Create the WireGuard device on top of the TUN.
	logger := device.NewLogger(device.LogLevelError, "meshrouterd: ")
	wgDev := device.NewDevice(tunDev, conn.NewDefaultBind(), logger)
	defer wgDev.Close()
	meshd.SetRoaming(wgDev, roaming)

	// Configure private key and listen port. The peer set is applied separately
	// from the peers.conf file so it can be updated without restarting.
	bootUAPI := fmt.Sprintf("private_key=%s\nlisten_port=%d\n", priv.Hex(), listenPort)
	if err := wgDev.IpcSet(bootUAPI); err != nil {
		return fmt.Errorf("set private key / listen port: %w", err)
	}
	if err := wgDev.Up(); err != nil {
		return fmt.Errorf("bring up WireGuard device: %w", err)
	}
	slog.Info("meshrouterd up", "tun", tunName, "mesh-addr", meshAddr, "cidr", meshCIDR, "port", listenPort, "mtu", mtu)

	// Apply initial peers immediately, then poll for changes.
	st.setPeerErr(applyPeers(wgDev, peersPath))
	go pollPeers(ctx, wgDev, peersPath, st)
	go st.run(ctx, wgDev)

	<-ctx.Done()
	slog.Info("meshrouterd shutting down")
	return nil
}

// setupInterface brings up tunName and adds a route for meshCIDR pointing to it.
// Both operations are performed via netlink inside the current network namespace,
// which is the RootlessKit netns when run via --network ns:<path>.
func setupInterface(tunName, meshCIDR string) error {
	link, err := netlink.LinkByName(tunName)
	if err != nil {
		return fmt.Errorf("get link %s: %w", tunName, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("link set %s up: %w", tunName, err)
	}
	_, dst, err := net.ParseCIDR(meshCIDR)
	if err != nil {
		return fmt.Errorf("parse mesh cidr %q: %w", meshCIDR, err)
	}
	route := &netlink.Route{LinkIndex: link.Attrs().Index, Dst: dst}
	if err := netlink.RouteAdd(route); err != nil {
		return fmt.Errorf("add route %s dev %s: %w", meshCIDR, tunName, err)
	}
	slog.Debug("interface ready", "tun", tunName, "route", meshCIDR)
	return nil
}

// gatewayAddr builds the netlink address to assign onto the mesh bridge
// device: meshAddr (a bare IP, e.g. 100.64.3.1) combined with the prefix
// length taken from meshSubnet (e.g. 100.64.3.0/24). Pure (no syscalls), so it
// can be unit-tested without a netlink socket.
func gatewayAddr(meshAddr, meshSubnet string) (*netlink.Addr, error) {
	_, subnet, err := net.ParseCIDR(meshSubnet)
	if err != nil {
		return nil, fmt.Errorf("parse mesh subnet %q: %w", meshSubnet, err)
	}
	ones, _ := subnet.Mask.Size()
	addr, err := netlink.ParseAddr(fmt.Sprintf("%s/%d", meshAddr, ones))
	if err != nil {
		return nil, fmt.Errorf("parse gateway address %s/%d: %w", meshAddr, ones, err)
	}
	return addr, nil
}

// assignGatewayAddress assigns meshAddr (the node's mesh gateway IP, e.g.
// 100.64.3.1) onto bridgeDev, using the prefix length from meshSubnet (e.g.
// 100.64.3.0/24). This replaces nerdctl's own gateway-assignment, which is
// suppressed by creating mesh0 --internal (see EnsureMeshNetwork). Idempotent:
// tolerates the address already being present so it's safe to call on every
// meshrouterd restart while the bridge device persists.
func assignGatewayAddress(bridgeDev, meshAddr, meshSubnet string) error {
	addr, err := gatewayAddr(meshAddr, meshSubnet)
	if err != nil {
		return err
	}
	link, err := netlink.LinkByName(bridgeDev)
	if err != nil {
		return fmt.Errorf("get link %s: %w", bridgeDev, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("link set %s up: %w", bridgeDev, err)
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			return nil // already assigned; stay quiet so the maintain loop doesn't spam
		}
		return fmt.Errorf("add address %s dev %s: %w", addr, bridgeDev, err)
	}
	slog.Info("mesh gateway address assigned", "bridge", bridgeDev, "addr", addr)
	return nil
}

// maintainGatewayAddress re-asserts the gateway address on the mesh bridge
// device on every poll tick until ctx ends. assignGatewayAddress is
// idempotent, so repeated success is a no-op; failure is expected until the
// bridge device appears (first container attach) and is logged at Debug,
// escalating to a single Warn only when a previously held address is lost.
func maintainGatewayAddress(ctx context.Context, bridgeDev, meshAddr, meshSubnet string, report func(error)) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	assigned := false
	assign := func() {
		err := assignGatewayAddress(bridgeDev, meshAddr, meshSubnet)
		report(err)
		switch {
		case err == nil:
			assigned = true
		case assigned:
			slog.Warn("mesh gateway address lost; retrying", "bridge", bridgeDev, "err", err)
			assigned = false
		default:
			slog.Debug("mesh gateway address not yet assignable", "bridge", bridgeDev, "err", err)
		}
	}
	assign()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			assign()
		}
	}
}

// applyPeers reads peersPath and feeds it to the WireGuard device via IpcSet.
// The file contains only the peer section (replace_peers=true + peer entries)
// as written by meshd's containerDevice. A missing file is not an error.
func applyPeers(dev *device.Device, peersPath string) error {
	data, err := os.ReadFile(peersPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		slog.Warn("read peers.conf", "path", peersPath, "err", err)
		return fmt.Errorf("read peers.conf: %w", err)
	}
	if err := dev.IpcSet(string(data)); err != nil {
		slog.Warn("apply peers.conf", "path", peersPath, "err", err)
		return fmt.Errorf("apply peers.conf: %w", err)
	}
	slog.Debug("peers applied", "path", peersPath)
	return nil
}

// pollPeers watches peersPath for mtime changes and re-applies the peer set on
// each change. It uses mtime polling (not inotify) because the file is written
// via atomic rename by meshd — inotify on the file descriptor would not fire
// across a rename. This mirrors the approach used by ingressd and proxyd.
func pollPeers(ctx context.Context, dev *device.Device, peersPath string, st *statusRecorder) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastMtime time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			info, err := os.Stat(peersPath)
			if err != nil {
				continue
			}
			if !info.ModTime().After(lastMtime) {
				continue
			}
			lastMtime = info.ModTime()
			st.setPeerErr(applyPeers(dev, peersPath))
		}
	}
}

// statusRecorder keeps the router's observable state and periodically
// replaces the status file next to peers.conf (see meshd.RouterStatus). Peer
// data comes from the device's UAPI dump through an allowlist; the dump
// itself, which includes the private key, is never stored or logged.
type statusRecorder struct {
	path string

	mu     sync.Mutex
	status meshd.RouterStatus
}

func newStatusRecorder(path, device, meshAddr string, listenPort int) *statusRecorder {
	return &statusRecorder{path: path, status: meshd.RouterStatus{Device: device, MeshAddr: meshAddr, ListenPort: listenPort}}
}

func (r *statusRecorder) setGateway(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Gateway.Set(err, time.Now())
}

func (r *statusRecorder) setDNS(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.DNS.Set(err, time.Now())
}

func (r *statusRecorder) setPeerErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.PeerError = ""
	if err != nil {
		r.status.PeerError = err.Error()
	}
}

// snapshot captures the current status with peers parsed from uapi.
func (r *statusRecorder) snapshot(uapi string, now time.Time) meshd.RouterStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.ObservedAt = now
	s.Peers = meshd.ParseUAPIPeers(uapi)
	return s
}

func (r *statusRecorder) run(ctx context.Context, dev *device.Device) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		uapi, err := dev.IpcGet()
		if err != nil {
			uapi = ""
			r.setPeerErr(fmt.Errorf("read device state: %w", err))
		}
		if err := meshd.WriteRouterStatus(r.path, r.snapshot(uapi, time.Now())); err != nil {
			slog.Warn("write router status", "path", r.path, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
