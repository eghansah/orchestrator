package control

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/doctor"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nettroubleshoot"
	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/eghansah/orchestrator/pkg/types"
)

// ingressStub answers like an ingressd bind: plain HTTP only, or PROXY only.
func ingressStub(acceptProxy bool) doctor.Dialer {
	return func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r := bufio.NewReader(server)
			first, err := r.ReadString('\n')
			if err != nil {
				return
			}
			isProxy := strings.HasPrefix(first, "PROXY ")
			if isProxy != acceptProxy {
				_, _ = server.Write([]byte("HTTP/1.0 400 Bad request\r\n\r\n"))
				return
			}
			_, _ = server.Write([]byte("HTTP/1.0 404 Not Found\r\n\r\n"))
		}()
		return client, nil
	}
}

func runDoctor(t *testing.T, c *cluster, req *gen.RunDoctorRequest) map[string]*gen.DoctorCheck {
	t.Helper()
	resp, err := c.ctrl.RunDoctor(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*gen.DoctorCheck{}
	for _, ck := range resp.Checks {
		out[ck.Id+" "+ck.Subject] = ck
	}
	wantOK := true
	for _, ck := range resp.Checks {
		if ck.Status == "fail" {
			wantOK = false
		}
	}
	if resp.Ok != wantOK {
		t.Errorf("ok = %v with checks %v", resp.Ok, resp.Checks)
	}
	return out
}

func find(t *testing.T, checks map[string]*gen.DoctorCheck, prefix string) *gen.DoctorCheck {
	t.Helper()
	for k, ck := range checks {
		if strings.HasPrefix(k, prefix) {
			return ck
		}
	}
	t.Fatalf("no check %q in %v", prefix, checks)
	return nil
}

func TestDoctorPrivateRegistryNeedsLogin(t *testing.T) {
	c := newCluster(t)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); ok && u == "bot" && p == "pw" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Www-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c.ctrl.probes = doctorProbes{http: srv.Client()}
	image := strings.TrimPrefix(srv.URL, "https://") + "/acme/api:v1"

	got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{Images: []string{image}}), "registry")
	if got.Status != "fail" || !strings.Contains(strings.Join(got.Next, " "), "ctl registry add") {
		t.Fatalf("no login: %+v", got)
	}

	if err := c.peer.ApplyRegistry(types.Registry{ID: "r1", Name: "private", URL: srv.URL, Username: "bot", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	if got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{Images: []string{image, image}}), "registry"); got.Status != "pass" || !strings.Contains(got.Message, "private") {
		t.Errorf("with login: %+v", got)
	}
	if n := len(runDoctor(t, c, &gen.RunDoctorRequest{Images: []string{image, image}})); n < 1 {
		t.Error("a repeated image should be tested once")
	}
}

func TestDoctorOpenBaoWhenSecretsAreDeclared(t *testing.T) {
	c := newCluster(t)
	c.ctrl.probes = doctorProbes{http: http.DefaultClient}
	if got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{}), "openbao"); got.Status != "skip" {
		t.Errorf("not needed: %+v", got)
	}
	got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{NeedsSecrets: true}), "openbao")
	if got.Status != "fail" || !strings.Contains(got.Message, "not configured") {
		t.Errorf("needed: %+v", got)
	}
}

func TestDoctorServicesNeedRunningBackends(t *testing.T) {
	c := newCluster(t)
	c.addNode("n1")
	c.upgraded()
	c.ctrl.probes = doctorProbes{http: http.DefaultClient}
	c.ctrl.actualStates = func() map[string]types.ActualWorkloadState {
		return map[string]types.ActualWorkloadState{"n1": {NodeID: "n1", ReportedAt: time.Now()}}
	}
	for _, wl := range []types.Workload{
		{ID: "up", Kind: types.KindContainer, Phase: types.PhaseRunning, NodeID: "n1", Container: &types.ContainerSpec{Name: "api", Image: "x"},
			PortAllocations: []types.PortAllocation{{ContainerPort: 8080, AllocatedPort: 30001}}},
		{ID: "down", Kind: types.KindContainer, Phase: types.PhaseFailed, NodeID: "n1", Container: &types.ContainerSpec{Name: "db", Image: "x"}},
	} {
		if err := c.peer.ApplyWorkload(wl); err != nil {
			t.Fatal(err)
		}
	}
	c.ctrl.setPlaceError("down", "pull access denied for ghcr.io/acme/db")
	for _, svc := range []types.Service{
		{ID: "s1", Name: "api", ContainerFQDN: "api", ContainerPort: 8080, SystemPort: 40001},
		{ID: "s2", Name: "pg", ContainerFQDN: "db", ContainerPort: 5432, SystemPort: 40002},
		{ID: "s3", Name: "ghost", ContainerFQDN: "web.ghost", ContainerPort: 80, SystemPort: 40003},
		{ID: "s4", Name: "wrongport", ContainerFQDN: "api", ContainerPort: 9999, SystemPort: 40004},
	} {
		if err := c.peer.ApplyService(svc); err != nil {
			t.Fatal(err)
		}
	}
	checks := runDoctor(t, c, &gen.RunDoctorRequest{})
	if got := find(t, checks, "service api →"); got.Status != "pass" {
		t.Errorf("healthy: %+v", got)
	}
	pg := find(t, checks, "service pg →")
	if pg.Status != "fail" || !strings.Contains(pg.Message, "pull access denied") || !strings.Contains(strings.Join(pg.Next, " "), "ctl inspect db") {
		t.Errorf("failed backend: %+v", pg)
	}
	if got := find(t, checks, "service ghost →"); got.Status != "fail" || !strings.Contains(got.Message, `no workload named "ghost"`) {
		t.Errorf("missing backend: %+v", got)
	}
	if got := find(t, checks, "service wrongport →"); got.Status != "fail" || !strings.Contains(got.Message, "9999") {
		t.Errorf("unpublished port: %+v", got)
	}
}

func writeIngressdState(t *testing.T, c *cluster, bind string) {
	t.Helper()
	dir := filepath.Join(c.ctrl.dataDir, "system")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ingressd.json"), []byte(`{"http_bind":"`+bind+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The deployment in the issue: host HAProxy with send-proxy in front of an
// ingressd that does not accept the PROXY protocol.
func TestDoctorFindsSendProxyMismatch(t *testing.T) {
	c := newCluster(t)
	writeIngressdState(t, c, "127.0.0.1:8080")
	cfg := "backend be\n    server ingressd 127.0.0.1:8080 send-proxy\n"
	c.ctrl.probes = doctorProbes{http: http.DefaultClient, dial: ingressStub(false),
		readCfg: func(path string) (string, error) {
			if path != "/etc/haproxy/haproxy.cfg" {
				t.Errorf("read %s", path)
			}
			return cfg, nil
		}}
	got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{}), "proxy-protocol")
	if got.Status != "fail" || !strings.Contains(got.Message, "HTTP 400") || !strings.Contains(strings.Join(got.Next, " "), "remove send-proxy") {
		t.Fatalf("mismatch: %+v", got)
	}

	// Fixed: the host proxy no longer sends it.
	c.ctrl.probes.readCfg = func(string) (string, error) { return "backend be\n    server ingressd 127.0.0.1:8080\n", nil }
	if got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{}), "proxy-protocol"); got.Status != "pass" {
		t.Errorf("consistent: %+v", got)
	}

	// A host config in another place.
	var read string
	c.ctrl.probes.readCfg = func(p string) (string, error) { read = p; return "", os.ErrNotExist }
	got = find(t, runDoctor(t, c, &gen.RunDoctorRequest{HaproxyConfig: "/srv/haproxy.cfg"}), "proxy-protocol")
	if read != "/srv/haproxy.cfg" || got.Status != "warn" {
		t.Errorf("read %q, %+v", read, got)
	}
}

func TestDoctorSkipsProxyCheckWithoutIngressd(t *testing.T) {
	c := newCluster(t)
	c.ctrl.probes = doctorProbes{http: http.DefaultClient}
	if got := find(t, runDoctor(t, c, &gen.RunDoctorRequest{}), "proxy-protocol"); got.Status != "skip" {
		t.Errorf("%+v", got)
	}
}

func TestDoctorExplainsACMEFailure(t *testing.T) {
	c := newCluster(t)
	if err := c.peer.ApplyDomain(types.Domain{ID: "d1", Name: "app.example.com", CertificateSource: "acme", Enabled: true,
		ACMELastError: "Timeout during connect (likely firewall problem)", ACMEFailures: 4}); err != nil {
		t.Fatal(err)
	}
	// Name resolves; port 80 never answers.
	c.ctrl.probes = doctorProbes{
		http:   &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, os.ErrDeadlineExceeded })},
		lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.7"}, nil },
	}
	checks := runDoctor(t, c, &gen.RunDoctorRequest{})
	got := find(t, checks, "acme app.example.com")
	if got.Status != "fail" || got.Scope != "external" || !strings.Contains(got.Message, "firewall") || !strings.Contains(got.Message, "4 failed attempts") {
		t.Fatalf("blocked port 80: %+v", got)
	}

	// A domain named explicitly is tested even though no record exists yet.
	c.ctrl.probes.lookup = func(context.Context, string) ([]string, error) { return nil, os.ErrNotExist }
	got = find(t, runDoctor(t, c, &gen.RunDoctorRequest{Domains: []string{"new.example.com"}}), "acme new.example.com")
	if got.Status != "fail" || !strings.Contains(got.Message, "no public DNS record") {
		t.Errorf("unregistered domain: %+v", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoctorLimitsRequestSize(t *testing.T) {
	c := newCluster(t)
	c.ctrl.probes = doctorProbes{http: http.DefaultClient}
	if _, err := c.ctrl.RunDoctor(context.Background(), &gen.RunDoctorRequest{Images: make([]string, 51)}); err == nil {
		t.Error("an oversized request was accepted")
	}
}

func TestDNSAndListenerChecks(t *testing.T) {
	base := doctor.Check{ID: "dns", Scope: doctor.Cluster}
	if c := dnsCheck(base, nil); c.Status != doctor.Warn {
		t.Errorf("unreadable: %+v", c)
	}
	if c := dnsCheck(base, &nettroubleshoot.ResolverReport{Problem: "this node injects no DNS"}); c.Status != doctor.Fail || !strings.Contains(c.Message, "no DNS") {
		t.Errorf("node problem: %+v", c)
	}
	bad := &nettroubleshoot.ResolverReport{Containers: []nettroubleshoot.ContainerResolver{
		{Container: "web", OK: true}, {Container: "api", Problem: "10.0.2.1 is listed before 10.4.0.1"}}}
	if c := dnsCheck(base, bad); c.Status != doctor.Fail || !strings.Contains(c.Message, "1 of 2") || !strings.Contains(c.Message, "api: 10.0.2.1") {
		t.Errorf("one container wrong: %+v", c)
	}
	bad.Containers[1].OK, bad.Containers[1].Problem = true, ""
	if c := dnsCheck(base, bad); c.Status != doctor.Pass {
		t.Errorf("all good: %+v", c)
	}

	if c := listenerCheck("n1", nil); c.Status != doctor.Skip {
		t.Errorf("no status file: %+v", c)
	}
	stale := &nettroubleshoot.ProxyListeners{Stale: true}
	if c := listenerCheck("n1", stale); c.Status != doctor.Fail || !strings.Contains(c.Message, "not reported recently") {
		t.Errorf("stale: %+v", c)
	}
	down := &nettroubleshoot.ProxyListeners{}
	down.Listeners = []proxycfg.ListenerState{{Service: "pg", Addr: "10.0.0.1:40002", Ready: false, Error: "address already in use"}, {Service: "api", Ready: true}}
	if c := listenerCheck("n1", down); c.Status != doctor.Fail || !strings.Contains(c.Message, "pg (10.0.0.1:40002): address already in use") {
		t.Errorf("a listener down: %+v", c)
	}
	down.Listeners = down.Listeners[1:]
	if c := listenerCheck("n1", down); c.Status != doctor.Pass {
		t.Errorf("all bound: %+v", c)
	}
}
