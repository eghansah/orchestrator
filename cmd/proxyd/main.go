package main

import (
	"encoding/json"
	"errors"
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
		statusPath: proxycfg.StatusPath(configPath),
		listeners:  make(map[string]listenerEntry),
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		slog.Warn("initial config load failed, waiting for file", "path", configPath, "err", err)
	} else {
		d.apply(cfg)
	}

	go d.retryLoop()
	go d.watchConfig()

	// Block forever — the daemon exits only on fatal errors in watchConfig.
	select {}
}

// daemon owns the set of active TCP listeners and the DNS server.
type daemon struct {
	configPath string
	nodeID     string
	statusPath string // listeners.json; empty disables status publishing

	mu        sync.Mutex
	cfg       proxycfg.Config
	listeners map[string]listenerEntry // key: "ip:port"
	failed    map[string]*bindFailure  // wanted listeners that are not bound, key: "ip:port"
	dnsServer *discovery.Server

	lastStatus []proxycfg.ListenerState
	lastWrite  time.Time
}

type desiredEntry struct {
	entry    proxycfg.Entry
	backends []string // dial candidates: the local loopback port or the remote node's SystemPort
}

// bindFailure tracks a listener that is wanted but could not be bound (or
// stopped accepting). The retry loop keeps trying until it succeeds.
type bindFailure struct {
	err      string
	attempts int
	since    time.Time
	lastLog  time.Time
}

// backendSet is the live backend list of a listener. Changing it takes effect
// for the next accepted connection without touching the socket.
type backendSet struct{ p atomic.Pointer[[]string] }

func (b *backendSet) load() []string {
	if v := b.p.Load(); v != nil {
		return *v
	}
	return nil
}

func (b *backendSet) store(v []string) { b.p.Store(&v) }

type listenerEntry struct {
	ln       net.Listener
	cancel   func() // closes the socket before returning
	stop     chan struct{}
	entry    proxycfg.Entry
	backends []string
	set      *backendSet
	next     *uint64 // round-robin cursor; persists for the life of the listener
	since    time.Time
}

const (
	retryInterval   = 2 * time.Second
	statusHeartbeat = 15 * time.Second
	failureLogEvery = 30 * time.Second
)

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

	desired := d.reconcileListeners(cfg)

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
		ports := e.LocalPorts
		if len(ports) == 0 {
			ports = []uint32{e.AllocatedPort}
		}
		backends := make([]string, len(ports))
		for i, p := range ports {
			backends[i] = fmt.Sprintf("127.0.0.1:%d", p)
		}
		return backends
	}

	if e.NodeDataIP == "" {
		return nil // remote node not yet known
	}
	return []string{fmt.Sprintf("%s:%d", e.NodeDataIP, e.SystemPort)}
}

// reconcileListeners makes the bound sockets match cfg and returns the wanted
// listeners. The caller holds d.mu.
//
//   - A listener whose backends changed keeps its socket; the new backends
//     apply to the next connection. Nothing is rebound, so a backend change
//     cannot race the old socket's close.
//   - A removed listener is closed before this returns, so its address can be
//     bound again immediately.
//   - A wanted listener that is not bound is bound now; on failure it is
//     recorded and retried by retryLoop, whether or not the config changes.
func (d *daemon) reconcileListeners(cfg proxycfg.Config) map[string]desiredEntry {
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

	if d.listeners == nil {
		d.listeners = make(map[string]listenerEntry)
	}
	if d.failed == nil {
		d.failed = make(map[string]*bindFailure)
	}

	for addr, le := range d.listeners {
		want, ok := desired[addr]
		if !ok {
			le.cancel()
			delete(d.listeners, addr)
			slog.Info("proxy listener stopped", "addr", addr, "service", le.entry.ServiceName)
			continue
		}
		if !entryEqual(want.entry, le.entry) || !slices.Equal(want.backends, le.backends) {
			le.set.store(want.backends)
			le.entry, le.backends = want.entry, want.backends
			d.listeners[addr] = le
			slog.Info("proxy listener backends updated", "addr", addr, "backends", want.backends,
				"service", want.entry.ServiceName)
		}
	}
	for addr := range d.failed {
		if _, ok := desired[addr]; !ok {
			delete(d.failed, addr)
		}
	}

	for addr, de := range desired {
		if _, running := d.listeners[addr]; !running {
			d.bind(addr, de)
		}
	}
	d.publishStatus(desired)
	return desired
}

// bind opens addr and starts serving it, or records why it could not. The
// caller holds d.mu.
func (d *daemon) bind(addr string, de desiredEntry) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		f := d.failed[addr]
		if f == nil {
			f = &bindFailure{since: time.Now()}
			d.failed[addr] = f
		}
		f.attempts++
		f.err = err.Error()
		if f.attempts == 1 || time.Since(f.lastLog) >= failureLogEvery {
			f.lastLog = time.Now()
			slog.Error("proxy listen failed; will keep retrying", "addr", addr, "service", de.entry.ServiceName,
				"attempts", f.attempts, "err", err)
		}
		return
	}
	if f := d.failed[addr]; f != nil {
		slog.Info("proxy listener recovered", "addr", addr, "service", de.entry.ServiceName, "attempts", f.attempts)
		delete(d.failed, addr)
	}
	stop := make(chan struct{})
	set := &backendSet{}
	set.store(de.backends)
	next := new(uint64)
	var once sync.Once
	d.listeners[addr] = listenerEntry{
		ln: ln,
		cancel: func() {
			once.Do(func() {
				close(stop)
				_ = ln.Close() // synchronous: the address is free when cancel returns
			})
		},
		stop:     stop,
		entry:    de.entry,
		backends: de.backends,
		set:      set,
		next:     next,
		since:    time.Now(),
	}
	go func() {
		proxyAccept(ln, set, next, stop)
		select {
		case <-stop: // we were asked to stop
		default:
			d.listenerDied(addr, stop)
		}
	}()
	slog.Info("proxy listener started", "addr", addr, "backends", de.backends,
		"service", de.entry.ServiceName, "local", de.entry.NodeID == d.nodeID)
}

// listenerDied handles a listener whose accept loop ended without being asked
// to: it is dropped and queued for rebinding by the retry loop.
func (d *daemon) listenerDied(addr string, stop chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	le, ok := d.listeners[addr]
	if !ok || le.stop != stop {
		return // already replaced or removed
	}
	le.cancel()
	delete(d.listeners, addr)
	if d.failed == nil {
		d.failed = make(map[string]*bindFailure)
	}
	d.failed[addr] = &bindFailure{err: "listener stopped accepting connections", attempts: 1, since: time.Now(), lastLog: time.Now()}
	slog.Error("proxy listener stopped accepting; rebinding", "addr", addr, "service", le.entry.ServiceName)
}

// retryLoop re-binds listeners that failed or died, and refreshes the status
// file, on a timer of its own: neither depends on config.json changing or on
// file-watching working.
func (d *daemon) retryLoop() {
	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()
	for range ticker.C {
		d.retryBinds()
	}
}

func (d *daemon) retryBinds() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reconcileListeners(d.cfg)
}

// publishStatus writes listeners.json when something changed, and at least
// every statusHeartbeat so readers can tell a live proxyd from a dead one.
// The caller holds d.mu.
func (d *daemon) publishStatus(desired map[string]desiredEntry) {
	if d.statusPath == "" {
		return
	}
	states := make([]proxycfg.ListenerState, 0, len(desired))
	for addr, de := range desired {
		st := proxycfg.ListenerState{Addr: addr, Service: de.entry.ServiceName, Backends: de.backends}
		if le, ok := d.listeners[addr]; ok {
			st.Ready, st.Since = true, le.since
		} else if f := d.failed[addr]; f != nil {
			st.Error, st.Attempts, st.Since = f.err, f.attempts, f.since
		}
		states = append(states, st)
	}
	slices.SortFunc(states, func(a, b proxycfg.ListenerState) int { return strings.Compare(a.Addr, b.Addr) })
	if d.lastStatus != nil && slices.EqualFunc(states, d.lastStatus, listenerStateEqual) && time.Since(d.lastWrite) < statusHeartbeat {
		return
	}
	err := proxycfg.WriteListenerStatus(d.statusPath, proxycfg.ListenerStatus{UpdatedAt: time.Now(), PID: os.Getpid(), Listeners: states})
	if err != nil {
		slog.Warn("cannot write listener status", "path", d.statusPath, "err", err)
		return
	}
	d.lastStatus, d.lastWrite = states, time.Now()
}

func listenerStateEqual(a, b proxycfg.ListenerState) bool {
	return a.Addr == b.Addr && a.Service == b.Service && a.Ready == b.Ready && a.Error == b.Error &&
		a.Attempts == b.Attempts && a.Since.Equal(b.Since) && slices.Equal(a.Backends, b.Backends)
}

// proxyAccept accepts connections on an already-bound listener and forwards
// each to one of the set's backends, round-robining per accepted connection via
// the shared next cursor. It returns when ln is closed. A transient accept
// error (such as running out of file descriptors) is waited out, not fatal.
func proxyAccept(ln net.Listener, set *backendSet, next *uint64, stop <-chan struct{}) {
	delay := 50 * time.Millisecond
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-stop:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("proxy accept failed", "addr", ln.Addr().String(), "err", err)
			time.Sleep(delay)
			delay = min(delay*2, time.Second)
			continue
		}
		delay = 50 * time.Millisecond
		backends := set.load()
		if len(backends) == 0 {
			_ = conn.Close()
			continue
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
		slices.Equal(a.LocalPorts, b.LocalPorts) &&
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
