package doctor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
)

func TestParseImage(t *testing.T) {
	for in, want := range map[string]ImageRef{
		"nginx":                      {Registry: "registry-1.docker.io", Repo: "library/nginx", Tag: "latest"},
		"nginx:1.27":                 {Registry: "registry-1.docker.io", Repo: "library/nginx", Tag: "1.27"},
		"bitnami/redis:7":            {Registry: "registry-1.docker.io", Repo: "bitnami/redis", Tag: "7"},
		"ghcr.io/acme/api:v2":        {Registry: "ghcr.io", Repo: "acme/api", Tag: "v2"},
		"ghcr.io/acme/api@sha256:ab": {Registry: "ghcr.io", Repo: "acme/api", Tag: "sha256:ab"},
		"localhost:5000/x":           {Registry: "localhost:5000", Repo: "x", Tag: "latest"},
		"127.0.0.1:7950/img:1":       {Registry: "127.0.0.1:7950", Repo: "img", Tag: "1"},
	} {
		got, err := ParseImage(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		got.Display = ""
		if got != want {
			t.Errorf("%s = %+v, want %+v", in, got, want)
		}
	}
	for _, bad := range []string{"", "-rm", "has space"} {
		if _, err := ParseImage(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// fakeRegistry answers like ghcr.io: manifests need a bearer token, and the
// token service hands one out only for the right credentials.
func fakeRegistry(t *testing.T, user, pass string) (ImageRef, *http.Client) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			u, p, ok := r.BasicAuth()
			if r.URL.Query().Get("scope") != "repository:acme/api:pull" {
				t.Errorf("token scope %q", r.URL.Query().Get("scope"))
			}
			if ok && (u != user || p != pass) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// Anonymous callers get a token that is not good for a private repo.
			tok := "anon"
			if ok {
				tok = "authed"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": tok})
		case strings.HasPrefix(r.URL.Path, "/v2/acme/api/manifests/"):
			switch r.Header.Get("Authorization") {
			case "Bearer authed":
				if strings.HasSuffix(r.URL.Path, "/missing") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.WriteHeader(http.StatusOK)
			case "Bearer anon":
				w.WriteHeader(http.StatusForbidden)
			default:
				w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="registry"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")
	ref, err := ParseImage(host + "/acme/api:v1")
	if err != nil {
		t.Fatal(err)
	}
	return ref, srv.Client()
}

func TestCheckPullPrivateRegistry(t *testing.T) {
	ref, hc := fakeRegistry(t, "bot", "s3cret")
	ctx := context.Background()

	// The case from the issue: a private image and no registry login.
	c := CheckPull(ctx, hc, ref, nil)
	if c.Status != Fail || !strings.Contains(c.Message, "no login") && !strings.Contains(c.Message, "none is configured") {
		t.Fatalf("no login: %+v", c)
	}
	if len(c.Next) == 0 || !strings.Contains(c.Next[0], "ctl registry add") || !strings.Contains(c.Next[0], ref.Registry) {
		t.Errorf("next = %v", c.Next)
	}

	c = CheckPull(ctx, hc, ref, &Login{Name: "ghcr", Username: "bot", Password: "wrong"})
	if c.Status != Fail || !strings.Contains(c.Message, "login ghcr was refused") || !strings.Contains(c.Next[0], "ctl registry update ghcr") {
		t.Errorf("wrong password: %+v", c)
	}
	if all := c.Message + strings.Join(c.Next, ""); strings.Contains(all, "wrong") || strings.Contains(all, "s3cret") {
		t.Error("a password appeared in the output")
	}

	c = CheckPull(ctx, hc, ref, &Login{Name: "ghcr", Username: "bot", Password: "s3cret"})
	if c.Status != Pass || !strings.Contains(c.Message, "login ghcr") {
		t.Errorf("good login: %+v", c)
	}

	missing := ref
	missing.Tag = "missing"
	c = CheckPull(ctx, hc, missing, &Login{Name: "ghcr", Username: "bot", Password: "s3cret"})
	if c.Status != Fail || !strings.Contains(c.Message, "signed in as bot") || !strings.Contains(c.Message, "does not exist") {
		t.Errorf("missing tag: %+v", c)
	}
}

func TestCheckPullPublicAndUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	ref, _ := ParseImage(strings.TrimPrefix(srv.URL, "https://") + "/open/img:1")
	if c := CheckPull(context.Background(), srv.Client(), ref, nil); c.Status != Pass || !strings.Contains(c.Message, "anonymously") {
		t.Errorf("public: %+v", c)
	}
	srv.Close()
	c := CheckPull(context.Background(), srv.Client(), ref, nil)
	if c.Status != Fail || c.Scope != External || !strings.Contains(c.Message, "cannot reach") {
		t.Errorf("unreachable: %+v", c)
	}
}

const hostCfg = `
backend be_ingressd_http
    server ingressd 127.0.0.1:8080 send-proxy   # forwards the client address
backend be_ingressd_https
    server ingressd localhost:8443 check
backend other
    server x 10.0.0.1:8080 send-proxy
`

func TestSendProxyLines(t *testing.T) {
	sending, plain := SendProxyLines(hostCfg, "127.0.0.1:8080")
	if len(sending) != 1 || !strings.Contains(sending[0], "127.0.0.1:8080") || len(plain) != 0 {
		t.Errorf("8080: sending %v plain %v", sending, plain)
	}
	sending, plain = SendProxyLines(hostCfg, "127.0.0.1:8443")
	if len(sending) != 0 || len(plain) != 1 {
		t.Errorf("8443 (localhost alias): sending %v plain %v", sending, plain)
	}
	if s, p := SendProxyLines(hostCfg, "127.0.0.1:9999"); len(s)+len(p) != 0 {
		t.Errorf("unrelated port matched: %v %v", s, p)
	}
}

// ingress behaves like HAProxy's bind: it parses either plain HTTP or, with
// acceptProxy, a PROXY v1 line first, and answers 400 to anything else.
func fakeIngress(acceptProxy bool) Dialer {
	return func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r := bufio.NewReader(server)
			first, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(first, "PROXY ") {
				if !acceptProxy {
					_, _ = server.Write([]byte("HTTP/1.0 400 Bad request\r\n\r\n"))
					return
				}
				if first, err = r.ReadString('\n'); err != nil {
					return
				}
			} else if acceptProxy {
				_, _ = server.Write([]byte("HTTP/1.0 400 Bad request\r\n\r\n"))
				return
			}
			_, _ = server.Write([]byte("HTTP/1.0 404 Not Found\r\n\r\n"))
		}()
		return client, nil
	}
}

func TestProbeProxyProtocol(t *testing.T) {
	ctx := context.Background()
	if p := ProbeProxyProtocol(ctx, fakeIngress(false), "x"); !p.Plain || p.WithProxy {
		t.Errorf("plain-only ingress: %+v", p)
	}
	if p := ProbeProxyProtocol(ctx, fakeIngress(true), "x"); p.Plain || !p.WithProxy {
		t.Errorf("proxy-only ingress: %+v", p)
	}
	refused := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	if p := ProbeProxyProtocol(ctx, refused, "x"); p.Err == "" {
		t.Errorf("refused: %+v", p)
	}
}

// The outage in the issue: host HAProxy sends the PROXY protocol, ingressd
// does not accept it, and every public request gets HTTP 400.
func TestProxyProtocolMismatchIsReported(t *testing.T) {
	ctx := context.Background()
	plainOnly := ProbeProxyProtocol(ctx, fakeIngress(false), "x")
	proxyOnly := ProbeProxyProtocol(ctx, fakeIngress(true), "x")
	const path = "/etc/haproxy/haproxy.cfg"

	c := CheckProxyProtocol("127.0.0.1:8080", plainOnly, hostCfg, path)
	if c.Status != Fail || !strings.Contains(c.Message, "HTTP 400") || !strings.Contains(c.Message, "send-proxy") || len(c.Next) < 2 {
		t.Fatalf("send-proxy to a plain ingressd: %+v", c)
	}
	if !strings.Contains(c.Next[0], "remove send-proxy") || !strings.Contains(c.Next[0], path) {
		t.Errorf("next = %v", c.Next)
	}

	// 8443's server line has no send-proxy: consistent with a plain ingressd.
	if c := CheckProxyProtocol("127.0.0.1:8443", plainOnly, hostCfg, path); c.Status != Pass {
		t.Errorf("consistent plain setup: %+v", c)
	}

	c = CheckProxyProtocol("127.0.0.1:8443", proxyOnly, hostCfg, path)
	if c.Status != Fail || !strings.Contains(c.Next[0], "add send-proxy") {
		t.Errorf("proxy-only ingressd behind a plain host proxy: %+v", c)
	}
	if c := CheckProxyProtocol("127.0.0.1:8080", proxyOnly, hostCfg, path); c.Status != Pass {
		t.Errorf("consistent proxy setup: %+v", c)
	}

	// Host configuration not readable: say what to verify instead of guessing.
	if c := CheckProxyProtocol("127.0.0.1:8080", plainOnly, "", path); c.Status != Warn || !strings.Contains(c.Message, "not readable") {
		t.Errorf("unreadable host config: %+v", c)
	}
	if c := CheckProxyProtocol("127.0.0.1:8080", ProxyProbe{Err: "connection refused"}, hostCfg, path); c.Status != Fail || c.Scope != Cluster {
		t.Errorf("ingressd down: %+v", c)
	}
}

func TestClassifyACMEError(t *testing.T) {
	for msg, want := range map[string]struct {
		scope Scope
		word  string
	}{
		"Timeout during connect (likely firewall problem)": {External, "firewall"},
		"Connection refused":                              {External, "nothing listens"},
		"DNS problem: NXDOMAIN looking up A for x":        {External, "no public DNS"},
		"too many failed authorizations (rateLimited)":    {External, "rate limiting"},
		"Invalid response from http://x/.well-known: 400": {Cluster, "HTTP 400"},
		"something new":                                   {Cluster, "not one this tool recognizes"},
	} {
		got := ClassifyACMEError(msg)
		if got.Scope != want.scope || !strings.Contains(got.Meaning, want.word) {
			t.Errorf("%q = %+v, want %v / %q", msg, got, want.scope, want.word)
		}
	}
}

func TestCheckDomain(t *testing.T) {
	addrs := []string{"203.0.113.7"}
	dnsErr := CheckDomain("a.example.com", HTTPProbe{DNSErr: "no such host"}, "", 0)
	if dnsErr.Status != Fail || dnsErr.Scope != External || !strings.Contains(dnsErr.Next[0], "A (or AAAA) record") {
		t.Errorf("dns: %+v", dnsErr)
	}

	// The hosting-provider firewall in the issue.
	blocked := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Err: "i/o timeout", Kind: "timeout"}, "", 0)
	if blocked.Status != Fail || blocked.Scope != External || !strings.Contains(blocked.Message, "firewall") || !strings.Contains(blocked.Message, "does not manage") {
		t.Errorf("timeout: %+v", blocked)
	}
	if strings.Contains(blocked.Message, "ctl firewall") || strings.Contains(strings.Join(blocked.Next, " "), "ufw") {
		t.Error("the check claims to manage the firewall")
	}

	if c := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Err: "refused", Kind: "refused"}, "", 0); c.Status != Fail || !strings.Contains(c.Message, "refused") {
		t.Errorf("refused: %+v", c)
	}
	if c := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Err: "EOF", Kind: "reset"}, "", 0); c.Status != Fail || !strings.Contains(c.Message, "PROXY") {
		t.Errorf("reset: %+v", c)
	}
	bad := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Status: 400}, "", 0)
	if bad.Status != Fail || bad.Scope != Cluster || !strings.Contains(bad.Message, "PROXY") {
		t.Errorf("400: %+v", bad)
	}

	ok := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Status: 404}, "", 0)
	if ok.Status != Pass || !strings.Contains(ok.Message, "probed from this node") {
		t.Errorf("reachable: %+v", ok)
	}
	warn := CheckDomain("a.example.com", HTTPProbe{Addrs: addrs, Status: 404}, "Timeout during connect (likely firewall problem)", 3)
	if warn.Status != Warn || !strings.Contains(warn.Message, "3 failed attempts") || !strings.Contains(warn.Message, "Timeout during connect") {
		t.Errorf("past failure, reachable now: %+v", warn)
	}
}

func TestProbeHTTP01(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, srv.Listener.Addr().String())
	}}}
	lookup := func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	p := ProbeHTTP01(context.Background(), lookup, hc, "app.example.com")
	if p.Status != http.StatusNotFound || !strings.HasPrefix(gotPath, "/.well-known/acme-challenge/") {
		t.Fatalf("probe = %+v path %q", p, gotPath)
	}

	nodns := func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") }
	if p := ProbeHTTP01(context.Background(), nodns, hc, "x.example.com"); p.DNSErr == "" || p.Status != 0 {
		t.Errorf("no dns: %+v", p)
	}

	srv.Close()
	p = ProbeHTTP01(context.Background(), lookup, hc, "app.example.com")
	if p.Kind != "refused" {
		t.Errorf("closed port kind = %q (%s)", p.Kind, p.Err)
	}
}

func TestClassifyNetErr(t *testing.T) {
	if classifyNetErr(syscall.ECONNREFUSED) != "refused" || classifyNetErr(context.DeadlineExceeded) != "timeout" || classifyNetErr(errors.New("EOF")) != "reset" {
		t.Error("classification")
	}
}

func TestSummaryAndFailed(t *testing.T) {
	cs := []Check{{Status: Pass}, {Status: Fail}, {Status: Warn}, {Status: Skip}, {Status: Pass}}
	if !Failed(cs) || Summary(cs) != "2 passed, 1 failed, 1 warning, 1 skipped" {
		t.Errorf("%v %s", Failed(cs), Summary(cs))
	}
	if Failed(cs[:1]) {
		t.Error("a pass is not a failure")
	}
}
