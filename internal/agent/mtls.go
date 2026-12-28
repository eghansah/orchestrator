package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/proxycfg"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	mtlsSyncInterval = 2 * time.Second
	// convertEvery spaces the restarts of a migration on one node.
	convertEvery = 15 * time.Second
	proxyReady   = 30 * time.Second
	// vipReuseAfter is how long a destination name must be gone before its
	// virtual IP may mean something else. Far beyond the 10 s DNS TTL.
	vipReuseAfter = time.Hour
)

// ProxyRuntime is what the manager needs from nerdctl.
type ProxyRuntime interface {
	EnsurePrivateNetwork(ctx context.Context, p nerdctl.PrivateNetwork) error
	EnsureProxy(ctx context.Context, s nerdctl.ProxySpec) error
	RemoveProxy(ctx context.Context, app string, network *nerdctl.PrivateNetwork) error
	RemoveProtected(ctx context.Context, name string) error
	RemoveForProtection(ctx context.Context, name string) error
	RemoveContainer(ctx context.Context, name string) error
	ListContainers(ctx context.Context) ([]types.ActualContainer, error)
	Proxies() []nerdctl.Proxy
}

// MTLSOptions configure a node's workload mTLS manager.
type MTLSOptions struct {
	NodeID  string
	DataDir string
	Image   string       // the proxy image; "" if this build has none
	Pool    netip.Prefix // private replica subnets are carved from this
	State   func() internraft.ClusterState
	Actual  func() map[string]types.ActualWorkloadState
	// Sign has the leader sign a certificate request.
	Sign    func(context.Context, *gen.SignWorkloadCertRequest) (string, error)
	MeshNet func() (string, error) // nil or "" without the mesh
	// Sensitive are host directories a protected application must not mount.
	Sensitive []string
}

// replicaSubnetBits gives each replica about 500 virtual IPs.
const replicaSubnetBits = 23

type vipEntry struct {
	Index    int       `json:"index"`
	LastSeen time.Time `json:"last_seen"`
}

type mtlsDisk struct {
	Slots map[string]int      `json:"slots"` // application container → subnet
	VIPs  map[string]vipEntry `json:"vips"`  // destination name → virtual IP
}

// MTLSManager keeps this node's workload proxies matching cluster state.
type MTLSManager struct {
	o  MTLSOptions
	rt ProxyRuntime

	mu             sync.Mutex
	disk           mtlsDisk
	wanted         map[string]string // app → security epoch written
	renewal        map[string]string // app → why renewal last failed
	refused        map[string]string // app → why it runs unprotected
	taken          map[int]bool      // subnets something else on this node uses
	replacing      string            // the container the leader is asked to place again
	lastConversion time.Time
	health         *tls.Certificate
	healthPEM      []byte
}

// NewMTLSManager loads the node's subnet and virtual IP assignments.
func NewMTLSManager(rt ProxyRuntime, o MTLSOptions) *MTLSManager {
	m := &MTLSManager{o: o, rt: rt, wanted: map[string]string{}, renewal: map[string]string{}, refused: map[string]string{}, taken: map[int]bool{}}
	if data, err := os.ReadFile(m.diskPath()); err == nil {
		if err := json.Unmarshal(data, &m.disk); err != nil {
			slog.Warn("mtls: cannot read node assignments", "err", err)
		}
	}
	if m.disk.Slots == nil {
		m.disk.Slots = map[string]int{}
	}
	if m.disk.VIPs == nil {
		m.disk.VIPs = map[string]vipEntry{}
	}
	return m
}

func (m *MTLSManager) root() string     { return filepath.Join(m.o.DataDir, "mtls") }
func (m *MTLSManager) diskPath() string { return filepath.Join(m.root(), "node.json") }
func (m *MTLSManager) dirs(app string) (config, status string) {
	base := filepath.Join(m.root(), "replicas", app)
	return filepath.Join(base, "config"), filepath.Join(base, "status")
}

// writeFile atomically replaces path, leaving it alone if already current.
func writeFile(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && string(old) == string(data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (m *MTLSManager) save() {
	data, err := json.MarshalIndent(m.disk, "", "  ")
	if err == nil {
		err = writeFile(m.diskPath(), data)
	}
	if err != nil {
		slog.Warn("mtls: cannot save node assignments", "err", err)
	}
}

func (m *MTLSManager) network(app string) (nerdctl.PrivateNetwork, error) {
	slots := 1 << (replicaSubnetBits - m.o.Pool.Bits())
	slot, ok := m.disk.Slots[app]
	if !ok {
		used := maps.Clone(m.taken)
		for _, s := range m.disk.Slots {
			used[s] = true
		}
		for slot = 0; used[slot]; slot++ {
		}
		if slot >= slots {
			return nerdctl.PrivateNetwork{}, fmt.Errorf("no private subnet left in %s (%d replicas)", m.o.Pool, slots)
		}
		m.disk.Slots[app] = slot
		m.save()
	}
	b := m.o.Pool.Masked().Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v += uint32(slot) << (32 - replicaSubnetBits)
	a := netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	return nerdctl.PrivateNetwork{Slot: slot, Subnet: netip.PrefixFrom(a, replicaSubnetBits)}, nil
}

// Index implements wlmtls.VIPs. Callers hold mu.
func (m *MTLSManager) Index(name string) (int, bool) {
	name = strings.ToLower(name)
	now := time.Now()
	if e, ok := m.disk.VIPs[name]; ok {
		if now.Sub(e.LastSeen) > time.Minute {
			e.LastSeen = now
			m.disk.VIPs[name] = e
			m.save()
		}
		return e.Index, true
	}
	capacity := nerdctl.PrivateNetwork{Subnet: netip.PrefixFrom(netip.IPv4Unspecified(), replicaSubnetBits)}.VIPs()
	used := map[int]string{}
	for n, e := range m.disk.VIPs {
		used[e.Index] = n
	}
	index := 0
	for index < capacity && used[index] != "" {
		index++
	}
	if index == capacity {
		oldest := ""
		for n, e := range m.disk.VIPs {
			if now.Sub(e.LastSeen) > vipReuseAfter && (oldest == "" || e.LastSeen.Before(m.disk.VIPs[oldest].LastSeen)) {
				oldest = n
			}
		}
		if oldest == "" {
			return 0, false
		}
		index = m.disk.VIPs[oldest].Index
		delete(m.disk.VIPs, oldest)
	}
	m.disk.VIPs[name] = vipEntry{Index: index, LastSeen: now}
	m.save()
	return index, true
}

// ensureCert keeps app's certificate current. A failed renewal is recorded
// and tolerated while the certificate held is still valid.
func (m *MTLSManager) ensureCert(ctx context.Context, app, workloadID, identity string, s types.MTLSSettings) error {
	config, _ := m.dirs(app)
	if err := writeFile(filepath.Join(config, wlmtls.CAFile), []byte(s.TrustBundle())); err != nil {
		return err
	}
	path := filepath.Join(config, wlmtls.CertFile)
	current, _ := os.ReadFile(path)
	signing, ok := s.SigningCA()
	if !ok {
		return errors.New("the cluster has no signing CA")
	}
	if !wlmtls.NeedsRenewal(current, identity, workloadID, signing, s.RenewBefore, time.Now()) {
		delete(m.renewal, app)
		return nil
	}
	err := func() error {
		key, csr, err := wlmtls.NewKeyAndCSR()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cert, err := m.o.Sign(ctx, &gen.SignWorkloadCertRequest{WorkloadId: workloadID, CsrPem: csr})
		if err != nil {
			return err
		}
		return writeFile(path, []byte(cert+key))
	}()
	if err == nil {
		delete(m.renewal, app)
		return nil
	}
	if m.renewal[app] != err.Error() {
		slog.Warn("mtls: certificate renewal failed", "container", app, "err", err)
		m.renewal[app] = err.Error()
	}
	if info, _, ierr := wlmtls.Inspect(current); ierr == nil && info.Identity == identity && time.Now().Before(info.NotAfter) {
		return nil
	}
	return fmt.Errorf("no valid certificate: %w", err)
}

type nodePlan struct {
	state internraft.ClusterState
	base  proxycfg.Config
	plan  wlmtls.Plan
}

// plan computes what every proxy on this node shares. Callers hold mu.
func (m *MTLSManager) plan() nodePlan {
	p := nodePlan{state: m.o.State()}
	if data, err := os.ReadFile(proxycfg.ConfigPath(m.o.DataDir)); err == nil {
		if err := json.Unmarshal(data, &p.base); err != nil {
			slog.Warn("mtls: cannot read DNS records", "err", err)
		}
	}
	p.plan = wlmtls.BuildPlan(p.state, m.o.Actual(), m.o.NodeID, p.base, m, time.Now())
	return p
}

func (m *MTLSManager) writeConfig(app string, wl types.Workload, net nerdctl.PrivateNetwork, p nodePlan) error {
	identity := wlmtls.Identity(wl)
	policy := wlmtls.PolicyFor(p.state, identity)
	outbound, dns := p.plan.ForSubnet(p.base, func(i int) string { return net.VIP(i).String() })
	cfg := wlmtls.SidecarConfig{
		Identity: identity, Replica: wl.ID,
		AppIP: net.AppIP().String(), PrivateIP: net.ProxyIP().String(), VIPPrefix: net.Subnet.String(),
		Inbound: wlmtls.Inbound{
			Ports:      wlmtls.Ports(p.state, identity),
			RequireTLS: wlmtls.Settings(p.state).Mode == types.MTLSStrict && !policy.OptedOut,
			Callers:    wlmtls.AllowedCallers(p.state, identity), ProxyProtocol: policy.ProxyProtocol,
		},
		Outbound: outbound, DNS: dns,
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	config, status := m.dirs(app)
	if err := os.MkdirAll(status, 0o700); err != nil {
		return err
	}
	m.wanted[app] = cfg.SecurityEpoch()
	return writeFile(filepath.Join(config, wlmtls.ConfigFile), data)
}

// ensureProxy writes everything one replica's proxy needs and runs it.
func (m *MTLSManager) ensureProxy(ctx context.Context, app string, wl types.Workload, ports []types.PortAllocation, p nodePlan, run bool) error {
	if m.o.Image == "" {
		return errors.New("this build has no proxy image (build with the with_mtlsproxy_image tag)")
	}
	net, err := m.network(app)
	if err != nil {
		return err
	}
	if run {
		// Another network may already use part of the range; move past it.
		for {
			err := m.rt.EnsurePrivateNetwork(ctx, net)
			if err == nil {
				break
			}
			if !strings.Contains(err.Error(), "overlaps") {
				return err
			}
			slog.Warn("mtls: private subnet is in use; trying the next", "subnet", net.Subnet, "err", err)
			m.taken[net.Slot] = true
			delete(m.disk.Slots, app)
			if net, err = m.network(app); err != nil {
				return err
			}
		}
	}
	if err := m.ensureCert(ctx, app, wl.ID, wlmtls.Identity(wl), wlmtls.Settings(p.state)); err != nil {
		return err
	}
	if err := m.writeConfig(app, wl, net, p); err != nil {
		return err
	}
	if !run {
		return nil
	}
	meshNet := ""
	if m.o.MeshNet != nil {
		if meshNet, err = m.o.MeshNet(); err != nil {
			return err
		}
	}
	config, status := m.dirs(app)
	return m.rt.EnsureProxy(ctx, nerdctl.ProxySpec{
		App: app, WorkloadID: wl.ID, Image: m.o.Image, Network: net, MeshNet: meshNet,
		Publish: ports, ConfigDir: config, StatusDir: status,
	})
}

func (m *MTLSManager) readStatus(app string) (wlmtls.ProxyStatus, error) {
	_, dir := m.dirs(app)
	var st wlmtls.ProxyStatus
	data, err := os.ReadFile(filepath.Join(dir, wlmtls.StatusFile))
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(data, &st)
}

// Prepare implements nerdctl.Protector.
func (m *MTLSManager) Prepare(ctx context.Context, workloadID string, spec types.ContainerSpec, ports []types.PortAllocation) (*nerdctl.Attachment, error) {
	state := m.o.State()
	settings := wlmtls.Settings(state)
	if settings.Mode == types.MTLSOff {
		return nil, m.detach(ctx, spec.Name)
	}
	wl, ok := state.Workloads[workloadID]
	if !ok {
		return nil, fmt.Errorf("workload %s has not reached this node's cluster state yet; retry", workloadID)
	}
	wl.Container, wl.PortAllocations = &spec, ports
	if why := wlmtls.Unsupported(wl, m.o.Sensitive...); why != "" {
		if err := m.detach(ctx, spec.Name); err != nil {
			return nil, err
		}
		if settings.Mode == types.MTLSStrict && settings.ProhibitOptOut {
			return nil, fmt.Errorf("refusing to run %s unprotected while opt-outs are prohibited: %s", spec.Name, why)
		}
		m.mu.Lock()
		m.refused[spec.Name] = why
		m.mu.Unlock()
		slog.Warn("mtls: running without a proxy; not enforced", "container", spec.Name, "reason", why)
		return nil, nil
	}
	if err := m.rt.RemoveForProtection(ctx, spec.Name); err != nil {
		return nil, err
	}

	start := func() (nerdctl.PrivateNetwork, string, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.refused, spec.Name)
		if err := m.ensureProxy(ctx, spec.Name, wl, ports, m.plan(), true); err != nil {
			return nerdctl.PrivateNetwork{}, "", err
		}
		net, err := m.network(spec.Name)
		return net, m.wanted[spec.Name], err
	}
	net, wanted, err := start()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(proxyReady)
	for {
		st, err := m.readStatus(spec.Name)
		if err == nil && st.Running && st.Applied == wanted && time.Since(st.UpdatedAt) < wlmtls.StatusMaxAge {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("proxy %s did not become ready: %s", nerdctl.ProxyName(spec.Name), st.Error)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return &nerdctl.Attachment{Network: net.AppNetwork(), IP: net.AppIP().String(), DNS: net.ProxyIP().String(), MAC: net.MAC(net.AppIP())}, nil
}

// detach removes a protected application and then its proxy, so that the
// application can be run without one.
func (m *MTLSManager) detach(ctx context.Context, app string) error {
	if err := m.rt.RemoveProtected(ctx, app); err != nil {
		return err
	}
	return m.Release(ctx, app)
}

// CheckStack implements nerdctl.Protector.
func (m *MTLSManager) CheckStack(name string) error {
	s := wlmtls.Settings(m.o.State())
	if s.Mode == types.MTLSStrict && s.ProhibitOptOut {
		return fmt.Errorf("refusing to run stack %s: Compose stacks cannot be protected and opt-outs are prohibited", name)
	}
	return nil
}

// Release implements nerdctl.Protector: it removes a replica's proxy, its
// private network and its credentials.
func (m *MTLSManager) Release(ctx context.Context, app string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	slot, ok := m.disk.Slots[app]
	config, _ := m.dirs(app)
	base := filepath.Dir(config)
	if !ok {
		return os.RemoveAll(base)
	}
	net, err := m.network(app)
	if err != nil {
		return err
	}
	net.Slot = slot
	if err := m.rt.RemoveProxy(ctx, app, &net); err != nil {
		return err
	}
	if err := os.RemoveAll(base); err != nil {
		return err
	}
	delete(m.disk.Slots, app)
	delete(m.wanted, app)
	delete(m.renewal, app)
	delete(m.refused, app)
	m.save()
	return nil
}

// Run keeps proxies current until ctx ends.
func (m *MTLSManager) Run(ctx context.Context) {
	ticker := time.NewTicker(mtlsSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.Sync(ctx); err != nil {
				slog.Warn("mtls: sync", "err", err)
			}
		}
	}
}

// Sync renews certificates, rewrites proxy configuration, restarts missing
// proxies, removes orphans and, one replica at a time, moves applications
// behind or out from behind a proxy.
func (m *MTLSManager) Sync(ctx context.Context) error {
	state := m.o.State()
	settings := wlmtls.Settings(state)
	if state.MTLS == nil && len(m.disk.Slots) == 0 {
		return nil // never configured: do nothing at all
	}
	containers, err := m.rt.ListContainers(ctx)
	if err != nil {
		return err
	}
	present := map[string]bool{}

	m.mu.Lock()
	var p nodePlan
	if settings.Mode != types.MTLSOff || len(m.disk.Slots) > 0 {
		p = m.plan()
		for _, problem := range p.plan.Problems {
			slog.Warn("mtls: " + problem)
		}
	}
	var errs []error
	meshNet := ""
	if m.o.MeshNet != nil {
		if meshNet, err = m.o.MeshNet(); err != nil {
			meshNet = "" // not ready; ensureProxy reports it
		}
	}
	// stale proxies were started from another image or before the mesh was on.
	stale := map[string]bool{}
	for _, proxy := range m.rt.Proxies() {
		stale[proxy.App] = proxy.Image != m.o.Image || (meshNet != "" && proxy.MeshNet != meshNet)
	}
	for _, c := range containers {
		present[c.Name] = true
		wl, ok := state.Workloads[c.WorkloadID]
		if !ok || wl.NodeID != m.o.NodeID || wl.Container == nil || c.ComposeProject != "" || wl.Phase == types.PhaseRemoving {
			continue
		}
		want := settings.Mode != types.MTLSOff && wlmtls.Unsupported(wl, m.o.Sensitive...) == ""
		has := c.MTLS != nil
		if want != has {
			// Placing it again is how its networks change. The leader is asked
			// to, for running ones only and one at a time.
			if m.replacing == "" && c.State == types.StateRunning && time.Since(m.lastConversion) >= convertEvery {
				m.replacing, m.lastConversion = c.Name, time.Now()
				slog.Info("mtls: asking for a container to be placed again", "container", c.Name, "mode", settings.Mode)
			}
		} else if m.replacing == c.Name {
			m.replacing = ""
		}
		// A proxy waiting to be removed is still kept current: with the mode
		// off it must accept plaintext from callers already replaced.
		if has {
			run := want && !c.MTLS.ProxyRunning
			// Replacing a running proxy cuts its connections, so a new image
			// reaches one replica at a time.
			if want && !run && stale[c.Name] && time.Since(m.lastConversion) >= convertEvery {
				run, m.lastConversion = true, time.Now()
			}
			if err := m.ensureProxy(ctx, c.Name, wl, wl.PortAllocations, p, run); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
			}
		}
	}
	var orphans []string
	for _, proxy := range m.rt.Proxies() {
		wl, ok := state.Workloads[proxy.WorkloadID]
		if !present[proxy.App] && (!ok || wl.NodeID != m.o.NodeID || wl.Phase == types.PhaseRemoving || settings.Mode == types.MTLSOff) {
			orphans = append(orphans, proxy.App)
		}
	}
	// A release can overtake a pass that listed the containers before it, which
	// then writes the replica's key again. No proxy is left to lead back to it,
	// so look at what this node holds. State is read afresh: a replica placed
	// here since the pass began must keep its own.
	assigned := map[string]bool{}
	for _, wl := range m.o.State().Workloads {
		if wl.NodeID == m.o.NodeID && wl.Container != nil && wl.Phase != types.PhaseRemoving {
			assigned[wl.Container.Name] = true
		}
	}
	for _, app := range m.held() {
		if !present[app] && !assigned[app] {
			orphans = append(orphans, app)
		}
	}
	if m.replacing != "" && (!present[m.replacing] || time.Since(m.lastConversion) > time.Minute) {
		m.replacing = "" // gone, or not acted on; pick again
	}
	if err := m.writeNodeIdentities(ctx, settings); err != nil {
		errs = append(errs, err)
	}
	m.mu.Unlock()

	slices.Sort(orphans)
	for _, app := range slices.Compact(orphans) {
		if err := m.Release(ctx, app); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// held names every replica this node has a subnet or credentials for. Callers
// hold mu.
func (m *MTLSManager) held() []string {
	apps := slices.Collect(maps.Keys(m.disk.Slots))
	entries, _ := os.ReadDir(filepath.Join(m.root(), "replicas"))
	for _, e := range entries {
		apps = append(apps, e.Name())
	}
	return apps
}

// writeNodeIdentities keeps the certificates the ingress and the node's own
// health probes use. Callers hold mu.
func (m *MTLSManager) writeNodeIdentities(ctx context.Context, s types.MTLSSettings) error {
	ingress := filepath.Join(m.o.DataDir, "ingress", "mtls")
	if s.Mode == types.MTLSOff {
		m.health, m.healthPEM = nil, nil
		return os.RemoveAll(ingress)
	}
	signing, ok := s.SigningCA()
	if !ok {
		return nil
	}
	issue := func(identity string, current []byte) ([]byte, error) {
		if !wlmtls.NeedsRenewal(current, identity, m.o.NodeID, signing, s.RenewBefore, time.Now()) {
			return current, nil
		}
		key, csr, err := wlmtls.NewKeyAndCSR()
		if err != nil {
			return current, err
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cert, err := m.o.Sign(ctx, &gen.SignWorkloadCertRequest{System: identity, CsrPem: csr})
		if err != nil {
			return current, err
		}
		return []byte(cert + key), nil
	}
	current, _ := os.ReadFile(filepath.Join(ingress, "client.pem"))
	bundle, err := issue(types.IdentityIngress, current)
	if err != nil {
		return fmt.Errorf("ingress certificate: %w", err)
	}
	if err := writeFile(filepath.Join(ingress, "client.pem"), bundle); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(ingress, "ca.pem"), []byte(s.TrustBundle())); err != nil {
		return err
	}
	health, err := issue(types.IdentityHealth, m.healthPEM)
	if err != nil {
		return fmt.Errorf("health probe certificate: %w", err)
	}
	cert, err := tls.X509KeyPair(health, health)
	if err != nil {
		return err
	}
	m.health, m.healthPEM = &cert, health
	return nil
}

// HealthTLS is how to probe a protected replica of identity.
func (m *MTLSManager) HealthTLS(identity string) *tls.Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(wlmtls.Settings(m.o.State()).TrustBundle()))
	cfg := &tls.Config{RootCAs: roots, ServerName: wlmtls.ServerName(identity), MinVersion: tls.VersionTLS13}
	if m.health != nil {
		cfg.Certificates = []tls.Certificate{*m.health}
	}
	return cfg
}

// Annotate adds what the proxies report to the protected containers.
func (m *MTLSManager) Annotate(containers []types.ActualContainer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range containers {
		c := &containers[i]
		c.Replace = c.Name == m.replacing
		if c.MTLS == nil {
			continue
		}
		c.MTLS.Wanted, c.MTLS.RenewalError = m.wanted[c.Name], m.renewal[c.Name]
		st, err := m.readStatus(c.Name)
		switch {
		case err != nil:
			c.MTLS.Error = "the proxy has reported no status"
			continue
		case time.Since(st.UpdatedAt) > wlmtls.StatusMaxAge:
			c.MTLS.Error, c.MTLS.ProxyRunning = "the proxy's status is stale", false
		default:
			c.MTLS.Error = st.Error
			c.MTLS.ProxyRunning = c.MTLS.ProxyRunning && st.Running
		}
		c.MTLS.Applied, c.MTLS.RequiresTLS = st.Applied, st.RequiresTLS
		c.MTLS.CertSerial, c.MTLS.CertNotAfter = st.CertSerial, st.CertNotAfter
	}
}
