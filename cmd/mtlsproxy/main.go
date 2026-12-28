// mtlsproxy runs beside one workload replica. It supervises the HAProxy that
// carries the replica's TCP traffic under mutual TLS, and answers the
// application's DNS queries with the virtual IPs that HAProxy listens on.
// See docs/workload-mtls.md.
//
// It fails closed: with no valid certificate HAProxy is stopped, and if
// HAProxy exits the proxy exits with it.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/eghansah/orchestrator/internal/discovery"
	"github.com/eghansah/orchestrator/internal/wlmtls"
)

const poll = time.Second

type supervisor struct {
	configDir, statusDir, haproxy string

	dns     *discovery.Server
	cmd     *exec.Cmd
	exited  chan error
	applied struct {
		inputs, epoch string
		cas           []string
		requireTLS    bool
	}
	failure string
}

func main() {
	s := &supervisor{}
	flag.StringVar(&s.configDir, "config-dir", wlmtls.ConfigDir, "directory holding config.json and certificates")
	flag.StringVar(&s.statusDir, "status-dir", wlmtls.StatusDir, "directory for status and the rendered config")
	flag.StringVar(&s.haproxy, "haproxy", "haproxy", "HAProxy binary")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT,
		syscall.SIGUSR1) // the HAProxy base image's stop signal
	defer stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		s.sync()
		select {
		case <-ctx.Done():
			s.stop()
			return
		case err := <-s.exited:
			slog.Error("haproxy exited; exiting so nothing is served without it", "err", err)
			os.Exit(1)
		case <-ticker.C:
		}
	}
}

// externalAddrs are the addresses callers can reach this proxy on: everything
// except loopback and the private network shared with the application.
func externalAddrs(privateSubnet netip.Prefix) ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		ip := p.Addr().Unmap()
		if ip.Is4() && !ip.IsLoopback() && !privateSubnet.Contains(ip) {
			out = append(out, ip)
		}
	}
	return out, nil
}

func (s *supervisor) sync() {
	var cfg wlmtls.SidecarConfig
	data, err := os.ReadFile(filepath.Join(s.configDir, wlmtls.ConfigFile))
	if err == nil {
		err = json.Unmarshal(data, &cfg)
	}
	if err != nil {
		s.fail("read config: " + err.Error())
		return
	}
	s.serveDNS(cfg)

	certPEM, err := os.ReadFile(filepath.Join(s.configDir, wlmtls.CertFile))
	if err != nil {
		s.stop()
		s.fail("no certificate: " + err.Error())
		return
	}
	info, _, err := wlmtls.Inspect(certPEM)
	if err != nil || !time.Now().Before(info.NotAfter) {
		s.stop()
		s.fail("certificate expired or unreadable; not serving")
		return
	}
	caPEM, err := os.ReadFile(filepath.Join(s.configDir, wlmtls.CAFile))
	if err != nil {
		s.stop()
		s.fail("no trust bundle: " + err.Error())
		return
	}
	privateSubnet, err := netip.ParsePrefix(cfg.VIPPrefix)
	if err != nil {
		s.fail("bad private subnet: " + err.Error())
		return
	}
	external, err := externalAddrs(privateSubnet)
	if err != nil {
		s.fail(err.Error())
		return
	}
	rendered, err := wlmtls.RenderHAProxy(cfg, external)
	if err != nil {
		s.fail(err.Error())
		return
	}

	inputs := fmt.Sprintf("%x", sha256.Sum256([]byte(rendered+"\x00"+string(certPEM)+"\x00"+string(caPEM))))
	if inputs == s.applied.inputs && s.cmd != nil {
		// A policy change that renders the same file, as for a replica with no
		// ports, is in force already.
		s.applied.epoch, s.applied.requireTLS = cfg.SecurityEpoch(), cfg.Inbound.RequireTLS
		s.failure = ""
		s.report(info)
		return
	}
	cas := splitPEM(string(caPEM))
	// Reloading keeps established connections. Restart instead when what is
	// admitted got stricter or a CA was withdrawn, so that they are cut.
	restart := s.applied.epoch != cfg.SecurityEpoch() ||
		slices.ContainsFunc(s.applied.cas, func(c string) bool { return !slices.Contains(cas, c) })
	if err := s.apply(rendered, restart); err != nil {
		// The old configuration keeps running unless it had to be replaced.
		if restart {
			s.stop()
		}
		s.fail(err.Error())
		return
	}
	s.applied.inputs, s.applied.epoch = inputs, cfg.SecurityEpoch()
	s.applied.cas, s.applied.requireTLS, s.failure = cas, cfg.Inbound.RequireTLS, ""
	s.report(info)
}

func splitPEM(bundle string) []string {
	const end = "-----END CERTIFICATE-----"
	var out []string
	for _, p := range strings.Split(bundle, end) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p+end)
		}
	}
	return out
}

func (s *supervisor) apply(rendered string, restart bool) error {
	path := filepath.Join(s.statusDir, "haproxy.cfg")
	next := path + ".next"
	if err := os.WriteFile(next, []byte(rendered), 0o600); err != nil {
		return err
	}
	if out, err := exec.Command(s.haproxy, "-c", "-f", next).CombinedOutput(); err != nil {
		return fmt.Errorf("haproxy rejected the configuration: %s", strings.TrimSpace(string(out)))
	}
	if err := os.Rename(next, path); err != nil {
		return err
	}
	if s.cmd != nil && !restart {
		slog.Info("reloading haproxy")
		return s.cmd.Process.Signal(syscall.SIGUSR2)
	}
	s.stop()
	cmd := exec.Command(s.haproxy, "-W", "-db", "-f", path)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// A listener that cannot bind makes HAProxy exit at once.
	select {
	case err := <-exited:
		return fmt.Errorf("haproxy did not start: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	s.cmd, s.exited = cmd, exited
	return nil
}

func (s *supervisor) stop() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM) // master-worker: stops at once
	select {
	case <-s.exited:
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
	s.cmd, s.exited = nil, nil
	s.applied.inputs = ""
}

func (s *supervisor) serveDNS(cfg wlmtls.SidecarConfig) {
	dnsCfg := cfg.DNS
	// Unrelated names go to this container's own resolvers, which are what any
	// other container on the node uses, not to a resolver that may be down.
	dnsCfg.DNSUpstream = ""
	if s.dns == nil {
		s.dns = discovery.Start(net.JoinHostPort(cfg.PrivateIP, "53"), dnsCfg)
		return
	}
	s.dns.Update(dnsCfg)
}

func (s *supervisor) fail(reason string) {
	if reason != s.failure {
		slog.Error("proxy", "err", reason)
		s.failure = reason
	}
	s.report(wlmtls.CertInfo{})
}

func (s *supervisor) report(info wlmtls.CertInfo) {
	st := wlmtls.ProxyStatus{
		Applied: s.applied.epoch, Running: s.cmd != nil,
		RequiresTLS: s.cmd != nil && s.applied.requireTLS,
		CertSerial:  info.Serial, CertNotAfter: info.NotAfter,
		Error: s.failure, UpdatedAt: time.Now(),
	}
	if s.dns != nil {
		if err := s.dns.Err(); err != nil {
			st.Error = errors.Join(errors.New("dns"), err).Error()
		}
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	path := filepath.Join(s.statusDir, wlmtls.StatusFile)
	if err := os.WriteFile(path+".tmp", data, 0o600); err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		slog.Warn("write status", "err", err)
	}
}
