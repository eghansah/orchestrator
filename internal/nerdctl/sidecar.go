package nerdctl

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

// Workload mTLS runs one proxy container per replica. The application's only
// network is private to the pair, so the proxy is the only way in. Neither
// iptables nor NET_ADMIN is involved: the isolation is the CNI bridge's own
// same-bridge policy, and the proxy gets its many addresses from static IPAM.

const (
	// MTLSLabel marks an application container that runs behind a proxy.
	MTLSLabel = "orchestrator.mtls"
	// ProxyLabel marks a proxy; its value is the application container's name.
	ProxyLabel         = "orchestrator.mtls-proxy"
	proxyWorkloadLabel = "orchestrator.mtls-proxy.workload-id"
	proxySpecLabel     = "orchestrator.mtls-proxy.spec"
	proxyImageLabel    = "orchestrator.mtls-image"
	proxyMeshLabel     = "orchestrator.mtls-mesh"

	proxySuffix  = ".mtls"
	privateNetNS = "omtls-"
)

// ProxyName is the proxy container of the application container app.
func ProxyName(app string) string { return app + proxySuffix }

// Offsets within a replica's private subnet.
const (
	appHost   = 2
	proxyHost = 3
	vipHost   = 10
)

// PrivateNetwork is one replica's subnet.
type PrivateNetwork struct {
	Slot   int
	Subnet netip.Prefix
}

func (p PrivateNetwork) host(n int) netip.Addr {
	b := p.Subnet.Masked().Addr().As4()
	v := binary.BigEndian.Uint32(b[:]) + uint32(n)
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}

func (p PrivateNetwork) GatewayIP() netip.Addr { return p.host(1) }
func (p PrivateNetwork) AppIP() netip.Addr     { return p.host(appHost) }
func (p PrivateNetwork) ProxyIP() netip.Addr   { return p.host(proxyHost) }

// VIPs is how many virtual IPs the subnet holds.
func (p PrivateNetwork) VIPs() int { return 1<<(32-p.Subnet.Bits()) - vipHost - 1 }

// VIP is the virtual IP with the given index.
func (p PrivateNetwork) VIP(i int) netip.Addr { return p.host(vipHost + i) }

// AppNetwork is the name of the network the application joins.
func (p PrivateNetwork) AppNetwork() string { return fmt.Sprintf("%s%d", privateNetNS, p.Slot) }

// proxyNetworkName is the same bridge as seen by the proxy, with its addresses.
func (p PrivateNetwork) proxyNetworkName() string { return p.AppNetwork() + "-px" }

// EnsurePrivateNetwork creates the replica's network in its two forms.
func (c *Client) EnsurePrivateNetwork(ctx context.Context, p PrivateNetwork) error {
	name := p.AppNetwork()
	info, err := c.NetworkNative(ctx, name)
	if err != nil {
		if _, err := c.run(ctx, "network", "create", "--subnet", p.Subnet.String(), "--gateway", p.GatewayIP().String(), name); err != nil {
			return fmt.Errorf("create private network %s: %w", name, err)
		}
		if info, err = c.NetworkNative(ctx, name); err != nil {
			return err
		}
	}
	if info.File == "" {
		return fmt.Errorf("nerdctl reports no conflist file for network %s", name)
	}
	raw, err := os.ReadFile(info.File)
	if err != nil {
		return err
	}
	derived, err := proxyConflist(raw, p)
	if err != nil {
		return fmt.Errorf("network %s: %w", name, err)
	}
	path := strings.TrimSuffix(info.File, name+".conflist") + p.proxyNetworkName() + ".conflist"
	if path == info.File {
		return fmt.Errorf("unexpected conflist name %s", info.File)
	}
	if old, err := os.ReadFile(path); err == nil && string(old) == string(derived) {
		return nil
	}
	if err := os.WriteFile(path+".tmp", derived, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// MAC is the hardware address a container holding ip on a private network is
// given. A recreated container takes over its predecessor's IP, and with a new
// MAC its peer would send to the old one until its neighbour entry expired,
// which leaves calls hanging for around half a minute.
func (p PrivateNetwork) MAC(ip netip.Addr) string {
	b := ip.As4()
	return fmt.Sprintf("02:00:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3])
}

// proxyConflist rewrites the private network's conflist to give a container on
// it the proxy address and every virtual IP.
func proxyConflist(raw []byte, p PrivateNetwork) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	plugins, ok := doc["plugins"].([]any)
	if !ok || len(plugins) == 0 {
		return nil, fmt.Errorf("conflist has no plugins")
	}
	bridge, ok := plugins[0].(map[string]any)
	if !ok || bridge["type"] != "bridge" {
		return nil, fmt.Errorf("conflist does not start with a bridge plugin")
	}
	addr := func(a netip.Addr) map[string]any {
		return map[string]any{"address": fmt.Sprintf("%s/%d", a, p.Subnet.Bits())}
	}
	addresses := []any{addr(p.ProxyIP())}
	addresses[0].(map[string]any)["gateway"] = p.GatewayIP().String()
	for i := range p.VIPs() {
		addresses = append(addresses, addr(p.VIP(i)))
	}
	bridge["ipam"] = map[string]any{"type": "static", "addresses": addresses}
	// Everything the plugins do per address costs an iptables rule each, which
	// with hundreds of addresses takes over a minute. None of it is needed
	// here: the proxy leaves through the default bridge, and the application's
	// view of this network installs the isolation rules.
	bridge["ipMasq"] = false
	doc["plugins"] = []any{bridge, map[string]any{"type": "tuning", "mac": p.MAC(p.ProxyIP())}}
	name := p.proxyNetworkName()
	sum := sha256.Sum256([]byte(name))
	doc["name"], doc["nerdctlID"] = name, hex.EncodeToString(sum[:])
	return json.MarshalIndent(doc, "", "  ")
}

// ProxySpec is a proxy container.
type ProxySpec struct {
	App        string
	WorkloadID string
	Image      string
	Network    PrivateNetwork
	MeshNet    string // "" without the mesh
	Publish    []types.PortAllocation
	ConfigDir  string // mounted read-only; holds the key
	StatusDir  string
}

func (c *Client) proxyRunArgs(s ProxySpec) []string {
	// bridge first: it carries the default route and the published ports.
	args := []string{"run", "-d", "--name", ProxyName(s.App), "--restart", "always", "--user", "0:0", "--network", "bridge"}
	if s.MeshNet != "" {
		args = append(args, "--network", s.MeshNet)
	}
	args = append(args, "--network", s.Network.proxyNetworkName())
	for _, pa := range s.Publish {
		if pa.AllocatedPort != 0 && !strings.EqualFold(pa.Protocol, "udp") {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d/tcp", pa.AllocatedPort, pa.ContainerPort))
		}
	}
	args = append(args,
		"-v", s.ConfigDir+":/etc/mtls:ro", "-v", s.StatusDir+":/run/mtls",
		"--label", ProxyLabel+"="+s.App, "--label", proxyWorkloadLabel+"="+s.WorkloadID)
	return args
}

// EnsureProxy runs the proxy, replacing one that was created differently.
func (c *Client) EnsureProxy(ctx context.Context, s ProxySpec) error {
	name := ProxyName(s.App)
	args := c.proxyRunArgs(s)
	sum := sha256.Sum256([]byte(strings.Join(args, "\x00") + "\x00" + s.Image))
	hash := hex.EncodeToString(sum[:8])
	if existing, err := c.InspectContainer(ctx, name); err == nil {
		if existing.Config.Labels[proxySpecLabel] == hash {
			if existing.State.Running {
				return nil
			}
			if _, err := c.run(ctx, "start", "--", name); err == nil {
				return nil
			}
			// A run that was cut short leaves a container that cannot start.
		}
		if err := c.removeProxyContainer(ctx, s.App); err != nil {
			return err
		}
	}
	args = append(args, "--label", proxySpecLabel+"="+hash, "--label", proxyImageLabel+"="+s.Image, "--label", proxyMeshLabel+"="+s.MeshNet)
	if isLocalhostImage(s.Image) {
		args = append([]string{"--insecure-registry"}, args...)
	}
	args = append(args, s.Image)
	if _, err := c.execAwaitingPort(ctx, false, "", args...); err != nil {
		return fmt.Errorf("run proxy %s: %w", name, err)
	}
	return nil
}

func (c *Client) removeProxyContainer(ctx context.Context, app string) error {
	name := ProxyName(app)
	_, _ = c.run(ctx, "stop", "--", name)
	_, err := c.run(ctx, "rm", "-f", "--", name)
	if err != nil && strings.Contains(err.Error(), "no such container") {
		return nil
	}
	return err
}

// RemoveProxy deletes app's proxy and, when given, its private network.
func (c *Client) RemoveProxy(ctx context.Context, app string, network *PrivateNetwork) error {
	if err := validateName(app); err != nil {
		return err
	}
	if err := c.removeProxyContainer(ctx, app); err != nil {
		return err
	}
	if network == nil {
		return nil
	}
	for _, n := range []string{network.proxyNetworkName(), network.AppNetwork()} {
		if _, err := c.run(ctx, "network", "rm", "--", n); err != nil {
			slog.Debug("nerdctl: remove private network", "network", n, "err", err)
		}
	}
	return nil
}

// RemoveForProtection removes an application container that runs without a
// proxy, so that it can be placed again behind one. It frees the host ports
// the proxy is about to publish.
func (c *Client) RemoveForProtection(ctx context.Context, name string) error {
	return c.removeApp(ctx, name, false)
}

// RemoveProtected removes an application container that runs behind a proxy,
// before the proxy and its network go.
func (c *Client) RemoveProtected(ctx context.Context, name string) error {
	return c.removeApp(ctx, name, true)
}

func (c *Client) removeApp(ctx context.Context, name string, protected bool) error {
	info, err := c.InspectContainer(ctx, name)
	if err != nil || (info.Config.Labels[MTLSLabel] != "") != protected {
		return nil
	}
	// The container is removed to be created again, which is refused while its
	// volumes are stranded: leave it running rather than take it down.
	if err := c.checkVolumesOf(ctx, name); err != nil {
		return err
	}
	// Nor can a new container take over an anonymous volume: it gets an empty one.
	if volumes := c.anonymousDataOf(ctx, info); len(volumes) > 0 {
		change := "on"
		if protected {
			change = "off"
		}
		return fmt.Errorf("container %s needs action: turning mTLS %s creates it again, which would leave behind the data in its "+
			"anonymous volumes (%s), so it keeps running as it is; copy what you need, then run: nerdctl -n %s rm -f %s",
			name, change, strings.Join(volumes, ", "), c.namespace, name)
	}
	_, _ = c.run(ctx, "stop", "--", name)
	_, err = c.run(ctx, "rm", "--", name)
	return err
}

// MeshNetwork is the network proxies join for cross-node traffic, "" without
// the mesh. It fails while the mesh is configured but not yet ready.
func (c *Client) MeshNetwork() (string, error) {
	name, _, _, err := c.containerNetwork()
	return name, err
}

// ── Observation ──────────────────────────────────────────────────────────────

// Proxy is a proxy container found on this node.
type Proxy struct {
	Container  types.ActualContainer
	App        string
	WorkloadID string
	Image      string // what it was started from
	MeshNet    string // the mesh network it was started on
}

// Proxies returns the proxies seen by the latest ListContainers.
func (c *Client) Proxies() []Proxy {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.proxies
}

// joinProxies removes proxies from containers and describes each protected
// application by what its proxy is: the proxy's mesh address is the replica's.
func (c *Client) joinProxies(containers []types.ActualContainer, labels []map[string]string, inspected map[string]ContainerInspectResult, meshNet string) []types.ActualContainer {
	var apps []types.ActualContainer
	var proxies []Proxy
	proxyOf := map[string]types.ActualContainer{}
	for i, ct := range containers {
		if app := labels[i][ProxyLabel]; app != "" {
			p := Proxy{Container: ct, App: app, WorkloadID: labels[i][proxyWorkloadLabel], Image: labels[i][proxyImageLabel], MeshNet: labels[i][proxyMeshLabel]}
			proxies = append(proxies, p)
			proxyOf[app] = ct
		}
	}
	for i, ct := range containers {
		if labels[i][ProxyLabel] != "" {
			continue
		}
		if labels[i][MTLSLabel] != "" {
			ct.MTLS = &types.ReplicaMTLS{}
			ct.MeshIP = ""
			if r, ok := inspected[ct.Name]; ok {
				ct.MTLS.Isolated = len(r.NetworkSettings.Networks) == 1 && len(r.HostConfig.PortBindings) == 0 &&
					labels[i][MTLSLabel] == onlyIP(r)
			}
			if p, ok := proxyOf[ct.Name]; ok && p.State == types.StateRunning {
				ct.MTLS.ProxyRunning = true
				if r, ok := inspected[p.Name]; ok {
					ct.MeshIP = networkIP(r, meshNet)
					ct.MTLS.ProxyIP = networkIP(r, "bridge")
				}
			}
		}
		apps = append(apps, ct)
	}
	c.mu.Lock()
	c.proxies = proxies
	c.mu.Unlock()
	return apps
}

func onlyIP(r ContainerInspectResult) string {
	for _, n := range r.NetworkSettings.Networks {
		return n.IPAddress
	}
	return ""
}
