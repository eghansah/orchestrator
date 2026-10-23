package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/eghansah/orchestrator/internal/discovery"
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
	dnsServer *discovery.Server
}

type desiredEntry struct {
	entry    proxycfg.Entry
	backends []string // dial candidates: the local loopback port or the remote node's SystemPort
}

type listenerEntry struct {
	cancel   func()
	entry    proxycfg.Entry
	backends []string
	next     *uint64 // round-robin cursor; persists across reloads since listenerEntry
	// is only replaced when entry/backends actually change, not reset every tick
}

// watchConfig uses fsnotify to detect config file changes and reloads on each write.
// Periodic reloads also cover missed events and directory/watch replacement.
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
	// Close the gap between the initial read and installing the watch.
	d.reload()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				d.pollConfig()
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
				d.pollConfig()
				return
			}
			slog.Warn("fsnotify error", "err", err)
		case <-ticker.C:
			d.reload()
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
	// Mesh IPs are never dialed from the host; see resolveBackends.
	desired := make(map[string]desiredEntry)
	for _, e := range cfg.Entries {
		if e.SystemPort == 0 {
			continue
		}
		listenAddr := fmt.Sprintf("%s:%d", cfg.DataIP, e.SystemPort)

		backends := resolveBackends(e, d.nodeID)
		if len(backends) == 0 {
			if e.NodeID == d.nodeID {
				slog.Warn("skipping service: no allocated port — ensure the workload declares this container port",
					"service", e.ServiceName, "system_port", e.SystemPort)
			} else {
				slog.Warn("skipping service: remote node has no known data IP",
					"service", e.ServiceName, "node", e.NodeID, "system_port", e.SystemPort)
			}
			continue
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

	if cfg.DNSAddr != d.cfg.DNSAddr && d.dnsServer != nil {
		d.dnsServer.Close()
		d.dnsServer = nil
	}
	if cfg.DNSAddr != "" {
		if d.dnsServer == nil {
			d.dnsServer = discovery.Start(cfg.DNSAddr, cfg)
		} else {
			d.dnsServer.Update(cfg)
		}
	}

	d.cfg = cfg
	slog.Info("config applied", "services", len(desired), "dns", cfg.DNSAddr)
}

// resolveBackends computes the dial candidates for a proxycfg.Entry: the
// container's loopback port if the workload runs on this node, or the remote
// node's proxyd (which handles the final hop) otherwise. Mesh IPs in the
// config are deliberately ignored: the bridge and mesh routes live inside the
// RootlessKit network namespace, so this host process has no route to them.
// Returns nil if no reachable backend can be resolved yet (e.g. the remote
// node's data IP is not yet known, or a local workload has no allocated port).
func resolveBackends(e proxycfg.Entry, localNodeID string) []string {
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
