package discovery

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/miekg/dns"
)

type responseRecorder struct {
	dns.ResponseWriter
	msg *dns.Msg
}

func (w *responseRecorder) WriteMsg(m *dns.Msg) error { w.msg = m; return nil }

func meshConfig(ip string) proxycfg.Config {
	return proxycfg.Config{DNSAddr: "127.0.0.1:5353", DataIP: "127.0.0.1",
		MeshEntries: []proxycfg.MeshEntry{{Name: "web", MeshIPs: []string{ip}}},
		Entries:     []proxycfg.Entry{{ServiceName: "web", NodeDataIP: "192.0.2.1", SystemPort: 40000}}}
}

func TestReplicaServiceDNSIncludesEveryNode(t *testing.T) {
	h := Handler(proxycfg.Config{Entries: []proxycfg.Entry{{
		ServiceName: "web", SystemPort: 40000,
		NodeDataIP: "10.0.0.5", NodeDataIPs: []string{"10.0.0.5", "10.0.0.6"},
	}}})
	for _, queryType := range []uint16{dns.TypeA, dns.TypeSRV} {
		name := "web.svc.local."
		if queryType == dns.TypeSRV {
			name = "_web._tcp.svc.local."
		}
		q := new(dns.Msg)
		q.SetQuestion(name, queryType)
		w := new(responseRecorder)
		h.ServeDNS(w, q)
		records := w.msg.Answer
		if queryType == dns.TypeSRV {
			if len(records) != 1 || records[0].(*dns.SRV).Port != 40000 {
				t.Fatalf("SRV answer = %v", records)
			}
			records = w.msg.Extra
		}
		if len(records) != 2 || records[0].(*dns.A).A.String() != "10.0.0.5" || records[1].(*dns.A).A.String() != "10.0.0.6" {
			t.Fatalf("replica node addresses = %v", records)
		}
	}
}

func TestQueryTypesAndMissingNames(t *testing.T) {
	h := Handler(meshConfig("100.64.1.2"))
	for _, tc := range []struct {
		name           string
		qtype          uint16
		rcode, answers int
	}{
		{"WEB.mesh.", dns.TypeA, dns.RcodeSuccess, 1},
		{"web.mesh.", dns.TypeAAAA, dns.RcodeSuccess, 0},
		{"web.mesh.", dns.TypeSRV, dns.RcodeSuccess, 0},
		{"missing.mesh.", dns.TypeA, dns.RcodeNameError, 0},
		{"missing.mesh.", dns.TypeAAAA, dns.RcodeNameError, 0},
		{"web.svc.local.", dns.TypeAAAA, dns.RcodeSuccess, 0},
		{"_web._tcp.svc.local.", dns.TypeSRV, dns.RcodeSuccess, 1},
	} {
		t.Run(tc.name+dns.TypeToString[tc.qtype], func(t *testing.T) {
			q := new(dns.Msg)
			q.SetQuestion(tc.name, tc.qtype)
			w := new(responseRecorder)
			h.ServeDNS(w, q)
			if w.msg.Rcode != tc.rcode || len(w.msg.Answer) != tc.answers {
				t.Fatalf("got %s, want rcode=%d answers=%d", w.msg, tc.rcode, tc.answers)
			}
		})
	}
}

func reserveDNSPort(t *testing.T) (string, net.Listener, net.PacketConn) {
	t.Helper()
	for range 10 {
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp", tcp.Addr().String())
		if err == nil {
			return tcp.Addr().String(), tcp, udp
		}
		tcp.Close()
	}
	t.Fatal("cannot reserve UDP and TCP DNS port")
	return "", nil, nil
}

func waitAnswer(t *testing.T, addr, network, ip string) {
	t.Helper()
	q := new(dns.Msg)
	q.SetQuestion("web.mesh.", dns.TypeA)
	client := &dns.Client{Net: network, Timeout: 100 * time.Millisecond}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		r, _, err := client.Exchange(q, addr)
		if err == nil && len(r.Answer) == 1 && r.Answer[0].(*dns.A).A.String() == ip {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s DNS at %s did not return %s", network, addr, ip)
}

func TestServerUpdatesWithoutRebindingAndRetriesFailedBinds(t *testing.T) {
	addr, tcp, udp := reserveDNSPort(t)
	s := Start(addr, meshConfig("100.64.1.2"))
	t.Cleanup(s.Close)
	// Both binds fail first. Releasing the ports must be enough to recover,
	// even without another config update or a process restart.
	time.Sleep(50 * time.Millisecond)
	if s.Err() == nil {
		t.Fatal("failed binds not reported by Err()")
	}
	tcp.Close()
	udp.Close()
	waitAnswer(t, addr, "udp", "100.64.1.2")
	waitAnswer(t, addr, "tcp", "100.64.1.2")
	if err := s.Err(); err != nil {
		t.Fatalf("listeners serving but Err() = %v", err)
	}
	s.Update(meshConfig("100.64.1.9"))
	waitAnswer(t, addr, "udp", "100.64.1.9")
	waitAnswer(t, addr, "tcp", "100.64.1.9")
	s.Close()
	// Close waits for both listeners, including a concurrent startup.
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	tcp.Close()
	udp, err = net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	udp.Close()
}

func TestCloseDuringStartup(t *testing.T) {
	for range 20 {
		Start("127.0.0.1:0", meshConfig("100.64.1.2")).Close()
	}
}

func TestGatewayForwardsPublicNamesThroughHostWithTCPFallback(t *testing.T) {
	upstream, tcp, udp := reserveDNSPort(t)
	ready := make(chan struct{}, 2)
	handler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(q)
		if w.RemoteAddr().Network() == "udp" {
			m.Truncated = true
		} else {
			m.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 5}, A: net.ParseIP("192.0.2.5").To4()}}
		}
		_ = w.WriteMsg(m)
	})
	for _, srv := range []*dns.Server{
		{Net: "tcp", Listener: tcp, Handler: handler, NotifyStartedFunc: func() { ready <- struct{}{} }},
		{Net: "udp", PacketConn: udp, Handler: handler, NotifyStartedFunc: func() { ready <- struct{}{} }},
	} {
		go func() { _ = srv.ActivateAndServe() }()
		t.Cleanup(func() { _ = srv.Shutdown() })
	}
	<-ready
	<-ready
	addr, gatewayTCP, gatewayUDP := reserveDNSPort(t)
	gatewayTCP.Close()
	gatewayUDP.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := meshConfig("100.64.1.2")
	cfg.DNSAddr = upstream
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ServeConfig(ctx, addr, path, nil) }()
	t.Cleanup(func() { cancel(); <-done })
	waitAnswer(t, addr, "udp", "100.64.1.2")
	q := new(dns.Msg)
	q.SetQuestion("public.example.", dns.TypeA)
	client := &dns.Client{Timeout: time.Second}
	r, _, err := client.Exchange(q, addr)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "192.0.2.5" || r.Truncated {
		t.Fatalf("gateway failed to forward public DNS with TCP retry: %s", r)
	}
}

func TestGatewayConfigAtomicUpdatesAndInvalidConfig(t *testing.T) {
	addr, tcp, udp := reserveDNSPort(t)
	tcp.Close()
	udp.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(cfg proxycfg.Config) {
		t.Helper()
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	write(meshConfig("100.64.1.2"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ServeConfig(ctx, addr, path, nil) }()
	t.Cleanup(func() { cancel(); <-done })
	waitAnswer(t, addr, "udp", "100.64.1.2")
	write(meshConfig("100.64.1.9"))
	waitAnswer(t, addr, "tcp", "100.64.1.9")
	if err := os.WriteFile(path, []byte("invalid JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2100 * time.Millisecond)
	waitAnswer(t, addr, "udp", "100.64.1.9")
	write(proxycfg.Config{})
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("disabling gateway DNS did not release listener")
}

func TestQualifiedComposeNames(t *testing.T) {
	h := Handler(proxycfg.Config{MeshEntries: []proxycfg.MeshEntry{
		{Name: "api.shop", MeshIPs: []string{"100.64.1.10", "100.64.2.10"}},
		{Name: "api-1.shop-0", MeshIPs: []string{"100.64.1.10"}},
	}})
	for _, tc := range []struct {
		name           string
		qtype          uint16
		rcode, answers int
	}{
		{"api.shop.mesh.", dns.TypeA, dns.RcodeSuccess, 2},
		{"API-1.Shop-0.mesh.", dns.TypeA, dns.RcodeSuccess, 1},
		{"api.shop.mesh.", dns.TypeAAAA, dns.RcodeSuccess, 0},
		{"shop.mesh.", dns.TypeA, dns.RcodeNameError, 0}, // never a bare stack record
		{"api.mesh.", dns.TypeA, dns.RcodeNameError, 0},
	} {
		q := new(dns.Msg)
		q.SetQuestion(tc.name, tc.qtype)
		w := new(responseRecorder)
		h.ServeDNS(w, q)
		if w.msg.Rcode != tc.rcode || len(w.msg.Answer) != tc.answers {
			t.Errorf("%s %s: got %s", tc.name, dns.TypeToString[tc.qtype], w.msg)
		}
		for _, rr := range w.msg.Answer {
			if rr.Header().Ttl != 5 {
				t.Errorf("%s: TTL %d, want 5", tc.name, rr.Header().Ttl)
			}
		}
	}
}

// An alias whose target has no eligible instance is configured: NOERROR with
// no answers, even after the config file round trip the resolvers read.
func TestConfiguredAliasWithoutEndpoints(t *testing.T) {
	data, err := json.Marshal(proxycfg.Config{MeshEntries: []proxycfg.MeshEntry{{Name: "payments-pinned"}, {Name: "payments-internal", MeshIPs: []string{"100.64.1.10"}}}})
	if err != nil {
		t.Fatal(err)
	}
	var cfg proxycfg.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	h := Handler(cfg)
	for _, tc := range []struct {
		name           string
		rcode, answers int
	}{
		{"payments-pinned.mesh.", dns.RcodeSuccess, 0},
		{"Payments-Internal.mesh.", dns.RcodeSuccess, 1},
		{"payments-missing.mesh.", dns.RcodeNameError, 0},
	} {
		q := new(dns.Msg)
		q.SetQuestion(tc.name, dns.TypeA)
		w := new(responseRecorder)
		h.ServeDNS(w, q)
		if w.msg.Rcode != tc.rcode || len(w.msg.Answer) != tc.answers {
			t.Errorf("%s: %s", tc.name, w.msg)
		}
	}
}
