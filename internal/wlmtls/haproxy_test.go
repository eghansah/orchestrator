package wlmtls

// Runs rendered configurations in real HAProxy processes, all on loopback.
// Skipped without a haproxy binary; scripts/test-mtls.sh runs it inside the
// HAProxy image. It proves the TLS and authorization behaviour of the
// configuration, not the container isolation around it.

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type identity struct{ bundle, cert, key string }

func issue(t *testing.T, ca types.WorkloadCA, name string, ttl time.Duration) identity {
	t.Helper()
	key, csr, err := NewKeyAndCSR()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := Sign(ca, csr, name, name+"-id", ttl, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return identity{cert + key, cert, key}
}

func newCA(t *testing.T) types.WorkloadCA {
	t.Helper()
	ca, err := NewCA(time.Now().Add(-48 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// app answers every connection with its name, after reading one line.
func app(t *testing.T, addr, name string) *syncBuffer {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	seen := &syncBuffer{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				seen.Write([]byte(line))
				io.WriteString(c, name+"\n")
			}()
		}
	}()
	return seen
}

type proxy struct{ log *syncBuffer }

// runProxy starts HAProxy with cfg rendered for one loopback "node".
func runProxy(t *testing.T, haproxy string, ca types.WorkloadCA, id identity, cfg SidecarConfig, external string) proxy {
	t.Helper()
	dir := t.TempDir()
	var addrs []netip.Addr
	if external != "" {
		addrs = append(addrs, netip.MustParseAddr(external))
	}
	text, err := RenderHAProxy(cfg, addrs)
	if err != nil {
		t.Fatal(err)
	}
	text = strings.ReplaceAll(text, ConfigDir+"/", dir+"/")
	text = strings.ReplaceAll(text, "abns@in", "abns@"+cfg.Identity+"-in")
	for name, data := range map[string]string{"haproxy.cfg": text, CertFile: id.bundle, CAFile: ca.CertPEM} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log := &syncBuffer{}
	cmd := exec.Command(haproxy, "-W", "-db", "-f", filepath.Join(dir, "haproxy.cfg"))
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("%s proxy:\n%s\n%s", cfg.Identity, text, log.String())
		}
	})
	time.Sleep(500 * time.Millisecond)
	return proxy{log}
}

// exchange sends a line and returns the reply, "" if the connection gave none.
func exchange(c net.Conn, err error) string {
	if err != nil {
		return ""
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "hello\n"); err != nil {
		return ""
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line)
}

func dial(addr string) string { return exchange(net.DialTimeout("tcp", addr, 2*time.Second)) }

func dialTLS(addr string, ca types.WorkloadCA, server string, client *identity) string {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(ca.CertPEM))
	cfg := &tls.Config{RootCAs: roots, ServerName: ServerName(server)}
	if client != nil {
		pair, err := tls.X509KeyPair([]byte(client.cert), []byte(client.key))
		if err != nil {
			panic(err)
		}
		// Present it even if the server's list of CAs does not cover it.
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
	d := &net.Dialer{Timeout: 2 * time.Second}
	return exchange(tls.DialWithDialer(d, "tcp", addr, cfg))
}

func waitFor(t *testing.T, log *syncBuffer, want string) {
	t.Helper()
	for range 50 {
		if strings.Contains(log.String(), want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("proxy log lacks %q:\n%s", want, log.String())
}

// callee is a proxy for name at external:port in front of app on 127.0.0.1.
func calleeConfig(name string, port uint32, in Inbound) SidecarConfig {
	in.Ports = []uint32{port}
	return SidecarConfig{Identity: name, Replica: name + "-id", AppIP: "127.0.0.1", PrivateIP: "127.0.9.9",
		VIPPrefix: "127.0.9.0/24", Inbound: in}
}

func TestHAProxyLive(t *testing.T) {
	haproxy, err := exec.LookPath("haproxy")
	if err != nil {
		t.Skip("no haproxy binary; see scripts/test-mtls.sh")
	}
	ca, otherCA := newCA(t), newCA(t)
	checkout := issue(t, ca, "checkout", time.Hour)
	reports := issue(t, ca, "reports", time.Hour)
	payments := issue(t, ca, "payments", time.Hour)
	ledger := issue(t, ca, "ledger", time.Hour)
	expired := issue(t, ca, "checkout", -time.Minute)
	untrusted := issue(t, otherCA, "checkout", time.Hour)
	ingress := issue(t, ca, types.IdentityIngress, time.Hour)
	health := issue(t, ca, types.IdentityHealth, time.Hour)

	// payments and ledger use the same application port.
	seen := app(t, "127.0.0.1:19000", "payments")
	in := runProxy(t, haproxy, ca, payments, calleeConfig("payments", 19000,
		Inbound{RequireTLS: true, Callers: []string{"checkout"}}), "127.0.0.2")
	app(t, "127.0.0.4:19000", "ledger")
	ledgerCfg := calleeConfig("ledger", 19000, Inbound{RequireTLS: true, Callers: []string{AnyWorkload}})
	ledgerCfg.AppIP = "127.0.0.4"
	ledgerIn := runProxy(t, haproxy, ca, ledger, ledgerCfg, "127.0.0.3")

	outbound := []Outbound{
		{Name: "payments.mesh", VIP: "127.0.1.10", Port: 19000, Servers: []Server{{Address: "127.0.0.2:19000", TLSName: ServerName("payments")}}},
		{Name: "ledger.mesh", VIP: "127.0.1.11", Port: 19000, Servers: []Server{{Address: "127.0.0.3:19000", TLSName: ServerName("ledger")}}},
		// A stale record: the address now belongs to another service.
		{Name: "stale.mesh", VIP: "127.0.1.12", Port: 19000, Servers: []Server{{Address: "127.0.0.3:19000", TLSName: ServerName("payments")}}},
	}
	caller := SidecarConfig{Identity: "checkout", Replica: "checkout-id", AppIP: "127.0.0.1", PrivateIP: "127.0.9.9",
		VIPPrefix: "127.0.9.0/24", Outbound: outbound}
	runProxy(t, haproxy, ca, checkout, caller, "")

	t.Run("authorized caller, identity logged", func(t *testing.T) {
		if got := dial("127.0.1.10:19000"); got != "payments" {
			t.Fatalf("checkout → payments = %q", got)
		}
		waitFor(t, in.log, `caller="checkout" replica="checkout-id" authz=allow`)
	})
	t.Run("same port, distinct destinations", func(t *testing.T) {
		if got := dial("127.0.1.11:19000"); got != "ledger" {
			t.Fatalf("checkout → ledger = %q", got)
		}
		waitFor(t, ledgerIn.log, `caller="checkout"`)
	})
	t.Run("wrong destination certificate", func(t *testing.T) {
		if got := dial("127.0.1.12:19000"); got != "" {
			t.Fatalf("reached %q through a record naming payments", got)
		}
	})
	t.Run("only the application may use the identity", func(t *testing.T) {
		d := &net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.7")}}
		if got := exchange(d.Dial("tcp", "127.0.1.10:19000")); got != "" {
			t.Fatalf("another source was proxied: %q", got)
		}
	})

	before := seen.String()
	for name, id := range map[string]*identity{
		"valid but unauthorized": &reports, "no certificate": nil, "expired": &expired,
		"untrusted CA": &untrusted, "ingress without authorization": &ingress,
	} {
		t.Run("rejected: "+name, func(t *testing.T) {
			if got := dialTLS("127.0.0.2:19000", ca, "payments", id); got != "" {
				t.Fatalf("got %q", got)
			}
		})
	}
	t.Run("rejected: plaintext", func(t *testing.T) {
		if got := dial("127.0.0.2:19000"); got != "" {
			t.Fatalf("got %q", got)
		}
	})
	if after := seen.String(); after != before {
		t.Errorf("a rejected connection reached the application: %q", strings.TrimPrefix(after, before))
	}
	waitFor(t, in.log, `caller="reports" replica="reports-id" authz=deny`)
	t.Run("health identity is admitted", func(t *testing.T) {
		if got := dialTLS("127.0.0.2:19000", ca, "payments", &health); got != "payments" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("opted out: plaintext and TLS, no enforcement", func(t *testing.T) {
		app(t, "127.0.0.1:19001", "legacy")
		out := runProxy(t, haproxy, ca, issue(t, ca, "legacy", time.Hour), calleeConfig("legacy", 19001,
			Inbound{Callers: []string{"checkout"}}), "127.0.0.5")
		if got := dial("127.0.0.5:19001"); got != "legacy" {
			t.Errorf("plaintext = %q", got)
		}
		if got := dialTLS("127.0.0.5:19001", ca, "legacy", &checkout); got != "legacy" {
			t.Errorf("TLS = %q", got)
		}
		if got := dialTLS("127.0.0.5:19001", ca, "legacy", &reports); got != "legacy" {
			t.Errorf("unlisted caller while not enforcing = %q", got)
		}
		waitFor(t, out.log, `caller="reports" replica="reports-id" authz=would-deny`)
		// A proxy's connection is never accepted without a certificate.
		if got := dialTLS("127.0.0.5:19001", ca, "legacy", nil); got != "" {
			t.Errorf("TLS without a certificate = %q", got)
		}
	})
}
