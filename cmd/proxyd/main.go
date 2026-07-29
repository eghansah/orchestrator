package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/miekg/dns"

	"github.com/eghansah/orchestrator/internal/proxycfg"
)

func main() {
	var configPath string
	var nodeID string
	flag.StringVar(&configPath, "config", "", "path to proxy config.json (required)")
	flag.StringVar(&nodeID, "node-id", "", "local node ID (required)")
	flag.Parse()

	if configPath == "" || nodeID == "" {
		fmt.Fprintln(os.Stderr, "usage: proxyd --config <path> --node-id <id>")
		os.Exit(1)
	}

	d := &daemon{
		configPath: configPath,
		nodeID:     nodeID,
		listeners:  make(map[string]listenerEntry),
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		slog.Warn("initial config load failed, waiting for file", "path", configPath, "err", err)
	} else {
		d.apply(cfg)
	}

	go d.watchConfig()

	// Block forever — the daemon exits only on fatal errors in watchConfig.
	select {}
}

// daemon owns the set of active TCP listeners and the DNS server.
type daemon struct {
	configPath string
	nodeID     string

	mu        sync.Mutex
	cfg       proxycfg.Config
	listeners map[string]listenerEntry // key: "ip:port"
	dnsStop   func()                   // stops the current DNS server pair
}

type desiredEntry struct {
	entry    proxycfg.Entry
	backends []string // dial candidates: mesh IPs if known, else the single local/remote fallback address
}

type listenerEntry struct {
	cancel   func()
	entry    proxycfg.Entry
	backends []string
	next     *uint64 // round-robin cursor; persists across reloads since listenerEntry
	// is only replaced when entry/backends actually change, not reset every tick
}

// watchConfig uses fsnotify to detect config file changes and reloads on each write.
// Falls back to polling every 5 seconds if fsnotify setup fails.
func (d *daemon) watchConfig() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("fsnotify unavailable, falling back to polling", "err", err)
		d.pollConfig()
		return
	}
	defer watcher.Close()

	// Watch the parent directory, not the file: the config is rewritten via
	// tmp + rename, which replaces the inode and would kill a file-level watch.
	dir := dirOf(d.configPath)
	if err := watcher.Add(dir); err != nil {
		slog.Warn("cannot watch config dir, falling back to polling", "dir", dir, "err", err)
		d.pollConfig()
		return
	}

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Name != d.configPath {
				continue
			}
			if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) {
				d.reload()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("fsnotify error", "err", err)
		}
	}
}

func (d *daemon) pollConfig() {
	var lastMod time.Time
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		info, err := os.Stat(d.configPath)
		if err != nil {
			continue
		}
		if info.ModTime().After(lastMod) {
			lastMod = info.ModTime()
			d.reload()
		}
	}
}

func (d *daemon) reload() {
	cfg, err := loadConfig(d.configPath)
	if err != nil {
		slog.Warn("config reload failed", "err", err)
		return
	}
	d.apply(cfg)
}

// apply reconciles active listeners and the DNS server against the new config.
func (d *daemon) apply(cfg proxycfg.Config) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// ── TCP listeners ────────────────────────────────────────────────────────

	// Build desired listeners for ALL services — local and remote.
	// Local: forward to the container's loopback port.
	// Remote: forward to the remote node's proxyd (which handles the final hop).
	// Mesh: forward directly to the container's mesh IP(s), bypassing both —
	// this is checked first by resolveBackends and, once known, makes the
	// local/remote distinction irrelevant.
	desired := make(map[string]desiredEntry)
	for _, e := range cfg.Entries {
		if e.SystemPort == 0 {
			continue
		}
		listenAddr := fmt.Sprintf("%s:%d", cfg.DataIP, e.SystemPort)

		backends := resolveBackends(e, d.nodeID)
		if len(backends) == 0 {
			if len(e.MeshIPs) == 0 && e.NodeID == d.nodeID && e.AllocatedPort == 0 {
				slog.Warn("skipping service: no allocated port — ensure the workload declares this container port",
					"service", e.ServiceName, "system_port", e.SystemPort)
			}
			continue // e.g. remote node not yet known
		}

		desired[listenAddr] = desiredEntry{entry: e, backends: backends}
	}

	// Stop listeners for removed or changed entries.
	for addr, le := range d.listeners {
		want, ok := desired[addr]
		if !ok || !entryEqual(want.entry, le.entry) || !slices.Equal(want.backends, le.backends) {
			le.cancel()
			delete(d.listeners, addr)
		}
	}

	// Start listeners for new entries.
	for addr, de := range desired {
		if _, running := d.listeners[addr]; running {
			continue
		}
		// Bind before spawning the goroutine: if net.Listen fails the entry is
		// never added to d.listeners, so the next config reload will retry.
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			slog.Error("proxy listen failed", "addr", addr, "err", err)
			continue
		}
		stop := make(chan struct{})
		backends := de.backends
		next := new(uint64)
		go func() {
			proxyAccept(ln, backends, next, stop)
		}()
		d.listeners[addr] = listenerEntry{
			cancel:   func() { close(stop) },
			entry:    de.entry,
			backends: de.backends,
			next:     next,
		}
		slog.Info("proxy listener started", "addr", addr, "backends", de.backends,
			"service", de.entry.ServiceName, "local", de.entry.NodeID == d.nodeID)
	}

	// ── DNS server ───────────────────────────────────────────────────────────

	dnsAddrChanged := cfg.DNSAddr != d.cfg.DNSAddr
	entriesChanged := !entriesEqual(cfg.Entries, d.cfg.Entries)

	if (dnsAddrChanged || entriesChanged || d.dnsStop == nil) && cfg.DNSAddr != "" {
		if d.dnsStop != nil {
			d.dnsStop()
		}
		d.dnsStop = startDNS(cfg)
	}

	d.cfg = cfg
	slog.Info("config applied", "services", len(desired), "dns", cfg.DNSAddr)
}

// resolveBackends computes the dial candidates for a proxycfg.Entry. Mesh IPs
// (paired with ContainerPort) are preferred whenever known; otherwise this
// falls back to today's behavior: the container's loopback port if the
// workload runs on this node, or the remote node's proxyd (which handles the
// final hop) otherwise. Returns nil if no viable backend can be resolved yet
// (e.g. the remote node's data IP is not yet known, or a local workload has
// no allocated port).
func resolveBackends(e proxycfg.Entry, localNodeID string) []string {
	if len(e.MeshIPs) > 0 {
		backends := make([]string, len(e.MeshIPs))
		for i, ip := range e.MeshIPs {
			backends[i] = fmt.Sprintf("%s:%d", ip, e.ContainerPort)
		}
		return backends
	}

	if e.NodeID == localNodeID {
		if e.AllocatedPort == 0 {
			return nil
		}
		return []string{fmt.Sprintf("127.0.0.1:%d", e.AllocatedPort)}
	}

	if e.NodeDataIP == "" {
		return nil // remote node not yet known
	}
	return []string{fmt.Sprintf("%s:%d", e.NodeDataIP, e.SystemPort)}
}

// proxyAccept accepts connections on an already-bound listener and forwards
// each to one of backends, round-robining across them per accepted
// connection via the shared next cursor. Closes ln when stop is closed.
func proxyAccept(ln net.Listener, backends []string, next *uint64, stop <-chan struct{}) {
	go func() {
		<-stop
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // stop channel closed or fatal error
		}
		idx := atomic.AddUint64(next, 1) % uint64(len(backends))
		go handleConn(conn, backends[idx])
	}
}

func handleConn(conn net.Conn, backendAddr string) {
	defer conn.Close()
	backend, err := net.Dial("tcp", backendAddr)
	if err != nil {
		slog.Warn("proxy dial backend failed", "backend", backendAddr, "err", err)
		return
	}
	defer backend.Close()
	copyBidirectional(conn, backend)
}

func copyBidirectional(a, b net.Conn) {
	type halfCloser interface{ CloseWrite() error }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		if hc, ok := a.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		if hc, ok := b.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()
	wg.Wait()
}

// ── DNS ───────────────────────────────────────────────────────────────────────

// startDNS launches UDP and TCP DNS listeners for the given config.
// Returns a stop function that shuts both down.
func startDNS(cfg proxycfg.Config) func() {
	// Build lookup table: service name → entry
	table := make(map[string]proxycfg.Entry, len(cfg.Entries))
	for _, e := range cfg.Entries {
		key := strings.ToLower(e.ServiceName)
		table[key] = e
	}

	// Build mesh lookup table: workload name → []mesh IPs
	meshTable := make(map[string][]string, len(cfg.MeshEntries))
	for _, e := range cfg.MeshEntries {
		meshTable[strings.ToLower(e.Name)] = e.MeshIPs
	}

	mux := dns.NewServeMux()
	mux.HandleFunc("svc.local.", makeSvcLocalHandler(table))
	mux.HandleFunc("mesh.", makeMeshHandler(meshTable))
	mux.HandleFunc(".", handleForward)

	udpSrv := &dns.Server{Addr: cfg.DNSAddr, Net: "udp", Handler: mux}
	tcpSrv := &dns.Server{Addr: cfg.DNSAddr, Net: "tcp", Handler: mux}

	go func() {
		if err := udpSrv.ListenAndServe(); err != nil {
			slog.Error("DNS UDP server error", "err", err)
		}
	}()
	go func() {
		if err := tcpSrv.ListenAndServe(); err != nil {
			slog.Error("DNS TCP server error", "err", err)
		}
	}()

	slog.Info("DNS server started", "addr", cfg.DNSAddr)

	return func() {
		_ = udpSrv.Shutdown()
		_ = tcpSrv.Shutdown()
	}
}

func makeSvcLocalHandler(table map[string]proxycfg.Entry) dns.HandlerFunc {
	return func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true

		if len(r.Question) == 0 {
			_ = w.WriteMsg(m)
			return
		}

		q := r.Question[0]
		qname := strings.ToLower(q.Name) // e.g. "api.myapp.svc.local."

		// Strip ".svc.local." suffix → "api.myapp"
		label := strings.TrimSuffix(qname, ".svc.local.")

		switch q.Qtype {
		case dns.TypeA:
			if e, ok := table[label]; ok {
				if ip := net.ParseIP(e.NodeDataIP).To4(); ip != nil {
					m.Answer = append(m.Answer, &dns.A{
						Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10},
						A:   ip,
					})
				}
			}

		case dns.TypeSRV:
			// _<service>._tcp.svc.local. → strip "_" and "._tcp"
			svcPart := strings.TrimPrefix(label, "_")
			svcPart = strings.TrimSuffix(svcPart, "._tcp")
			if e, ok := table[svcPart]; ok {
				target := e.ServiceName + ".svc.local."
				m.Answer = append(m.Answer, &dns.SRV{
					Hdr:      dns.RR_Header{Name: q.Name, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: 10},
					Priority: 10,
					Weight:   100,
					Port:     uint16(e.SystemPort),
					Target:   target,
				})
				if ip := net.ParseIP(e.NodeDataIP).To4(); ip != nil {
					m.Extra = append(m.Extra, &dns.A{
						Hdr: dns.RR_Header{Name: target, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10},
						A:   ip,
					})
				}
			}
		}

		if len(m.Answer) == 0 {
			m.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(m)
	}
}

// makeMeshHandler returns a dns.HandlerFunc for the "mesh." zone. It answers
// A queries for "<workload>.mesh." with all live mesh IPs of that workload,
// implementing simple multi-A round-robin across replica instances.
func makeMeshHandler(table map[string][]string) dns.HandlerFunc {
	return func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true

		if len(r.Question) == 0 {
			_ = w.WriteMsg(m)
			return
		}

		q := r.Question[0]
		qname := strings.ToLower(q.Name) // e.g. "web.mesh."
		label := strings.TrimSuffix(qname, ".mesh.")

		if q.Qtype == dns.TypeA {
			if ips, ok := table[label]; ok {
				for _, ipStr := range ips {
					if ip := net.ParseIP(ipStr).To4(); ip != nil {
						m.Answer = append(m.Answer, &dns.A{
							Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 5},
							A:   ip,
						})
					}
				}
			}
		}

		if len(m.Answer) == 0 {
			m.Rcode = dns.RcodeNameError // NXDOMAIN
		}
		_ = w.WriteMsg(m)
	}
}

// handleForward proxies non-svc.local queries to upstream nameservers.
func handleForward(w dns.ResponseWriter, r *dns.Msg) {
	client := &dns.Client{Timeout: 4 * time.Second}
	for _, ns := range readUpstreams() {
		resp, _, err := client.Exchange(r, ns)
		if err != nil {
			continue
		}
		resp.Id = r.Id
		_ = w.WriteMsg(resp)
		return
	}
	m := new(dns.Msg)
	m.SetReply(r)
	m.Rcode = dns.RcodeServerFailure
	_ = w.WriteMsg(m)
}

func readUpstreams() []string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return []string{"8.8.8.8:53"}
	}
	defer f.Close()
	var servers []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "nameserver") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			servers = append(servers, net.JoinHostPort(fields[1], "53"))
		}
	}
	if len(servers) == 0 {
		return []string{"8.8.8.8:53"}
	}
	return servers
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func loadConfig(path string) (proxycfg.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return proxycfg.Config{}, err
	}
	var cfg proxycfg.Config
	return cfg, json.Unmarshal(data, &cfg)
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[:i]
		}
	}
	return "."
}

// entryEqual compares two proxycfg.Entry values field by field. proxycfg.Entry
// is no longer comparable with ==/!= now that it carries a MeshIPs []string
// field, so this replaces the direct comparisons previously used here.
func entryEqual(a, b proxycfg.Entry) bool {
	return a.ServiceName == b.ServiceName &&
		a.SystemPort == b.SystemPort &&
		a.AllocatedPort == b.AllocatedPort &&
		a.NodeID == b.NodeID &&
		a.NodeDataIP == b.NodeDataIP &&
		a.ContainerPort == b.ContainerPort &&
		slices.Equal(a.MeshIPs, b.MeshIPs)
}

func entriesEqual(a, b []proxycfg.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]proxycfg.Entry, len(a))
	for _, e := range a {
		m[e.ServiceName] = e
	}
	for _, e := range b {
		v, ok := m[e.ServiceName]
		if !ok || !entryEqual(v, e) {
			return false
		}
	}
	return true
}
