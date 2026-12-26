package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/ingresscfg"
	"github.com/eghansah/orchestrator/pkg/types"
)

func newTestDaemon() *daemon {
	return &daemon{
		haproxyBin: "haproxy",
		certsDir:   "/tmp/ingressd-test-certs",
		httpAddr:   ":80",
		httpsAddr:  ":443",
	}
}

// TestGenerateHAProxyCfgNoMeshIPs is a regression guard: a backend with no
// MeshIPs must produce byte-for-byte the same output as before mesh routing
// existed — a single "server primary <NodeDataIP>:<SystemPort> check" line,
// no "balance roundrobin", no "server meshN" lines.
func TestGenerateHAProxyCfgNoMeshIPs(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{
		Backends: []ingresscfg.Backend{
			{ID: "web", NodeDataIP: "10.0.0.5", SystemPort: 43000},
		},
	}

	got := d.generateHAProxyCfg(cfg)

	want := `global
    log stdout format raw local0
    maxconn 4096
    ssl-default-bind-options ssl-min-ver TLSv1.2
    ssl-default-bind-ciphers ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305
    ssl-default-bind-ciphersuites TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256:TLS_AES_128_GCM_SHA256

defaults
    mode http
    timeout connect 5s
    timeout client  30s
    timeout server  30s
    log global
    option httplog
    option forwardfor

frontend fe_http
    bind :80
    http-request set-header X-Forwarded-Proto http
    capture request header Host len 64
    default_backend be_web

backend be_web
    server primary 10.0.0.5:43000 check

backend be_default
    http-request deny deny_status 502

`
	if got != want {
		t.Fatalf("generateHAProxyCfg output changed for no-MeshIPs backend (regression guard).\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestGenerateHAProxyCfgSecureHTTPS(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{Backends: []ingresscfg.Backend{
		{ID: "secure", Host: "secure.example.com", TLSCert: "cert", TLSKey: "key"},
		{ID: "plain", Host: "plain.example.com"},
	}}
	got := d.generateHAProxyCfg(cfg)
	http := frontendBlock(t, got, "fe_http")
	https := frontendBlock(t, got, "fe_https")
	if !strings.Contains(got, "ssl-default-bind-options ssl-min-ver TLSv1.2") {
		t.Fatal("TLS minimum version is missing")
	}
	if !strings.Contains(got, "ssl-default-bind-ciphers ECDHE-ECDSA-AES128-GCM-SHA256:") || strings.Contains(got, "ssl-default-bind-ciphers AES") {
		t.Fatal("TLS 1.2 forward secrecy cipher list is missing")
	}
	if !strings.Contains(https, "ssl crt "+d.certsDir+"/ strict-sni") {
		t.Fatal("HTTPS listener accepts unknown SNI names")
	}
	if !strings.Contains(http, "http-request redirect scheme https code 308 if { hdr(host) -i secure.example.com }") || strings.Contains(http, "redirect scheme https code 308 if { hdr(host) -i plain.example.com }") {
		t.Fatalf("HTTP redirect should apply only to the TLS host:\n%s", http)
	}
	if !strings.Contains(https, "http-request set-header X-Forwarded-Proto https") || !strings.Contains(https, "http-response set-header Strict-Transport-Security \"max-age=31536000\"") {
		t.Fatalf("HTTPS security headers are missing:\n%s", https)
	}
	d.httpsAddr = ""
	if strings.Contains(d.generateHAProxyCfg(cfg), "redirect scheme https") {
		t.Fatal("HTTP redirects to a disabled HTTPS listener")
	}
}

func TestGenerateHAProxyCfgCustomTLSPolicy(t *testing.T) {
	d := newTestDaemon()
	policy := types.DefaultIngressTLSPolicy()
	policy.MinVersion = "TLSv1.3"
	policy.TLS12Ciphers = "ECDHE-ECDSA-AES128-GCM-SHA256"
	policy.TLS13Ciphers = "TLS_AES_128_GCM_SHA256"
	policy.StrictSNI = false
	policy.RedirectHTTP = false
	policy.HSTSMaxAge = 0
	got := d.generateHAProxyCfg(ingresscfg.Config{
		TLSPolicy: policy,
		Backends:  []ingresscfg.Backend{{ID: "web", Host: "app.example.com", TLSCert: "cert", TLSKey: "key"}},
	})
	for _, want := range []string{
		"ssl-min-ver TLSv1.3", "ssl-default-bind-ciphers ECDHE-ECDSA-AES128-GCM-SHA256\n",
		"ssl-default-bind-ciphersuites TLS_AES_128_GCM_SHA256\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "Strict-Transport-Security \"max-age=0\"") {
		t.Fatal("zero max-age does not clear a previously cached HSTS policy")
	}
	for _, absent := range []string{"strict-sni", "redirect scheme https"} {
		if strings.Contains(got, absent) {
			t.Errorf("unexpected %q in:\n%s", absent, got)
		}
	}
}

func frontendBlock(t *testing.T, cfg, name string) string {
	t.Helper()
	marker := "frontend " + name + "\n"
	start := strings.Index(cfg, marker)
	if start < 0 {
		t.Fatalf("frontend %q not found in:\n%s", name, cfg)
	}
	rest := cfg[start+len(marker):]
	return strings.SplitN(rest, "\n\n", 2)[0]
}

func TestGenerateHAProxyCfgPerRuleResponseTimeout(t *testing.T) {
	d := newTestDaemon()
	got := d.generateHAProxyCfg(ingresscfg.Config{Backends: []ingresscfg.Backend{
		{ID: "slow", Host: "slow.example.com", NodeDataIP: "10.0.0.5", SystemPort: 43000, ResponseTimeoutSeconds: 120},
		{ID: "normal", Host: "normal.example.com", NodeDataIP: "10.0.0.6", SystemPort: 43001},
	}})
	if !strings.Contains(backendBlock(t, got, "be_slow"), "timeout server 120s") {
		t.Fatalf("slow backend is missing its response timeout:\n%s", got)
	}
	if strings.Contains(backendBlock(t, got, "be_normal"), "timeout server") {
		t.Fatalf("default backend should inherit the 30s timeout:\n%s", got)
	}
}

// TestGenerateHAProxyCfgSingleMeshIP checks that a backend with exactly one
// known mesh IP dials the mesh address directly (no "balance roundrobin"
// needed for a single candidate) instead of the NodeDataIP/SystemPort fallback.
func TestGenerateHAProxyCfgSingleMeshIP(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{
		Backends: []ingresscfg.Backend{
			{ID: "web", NodeDataIP: "10.0.0.5", SystemPort: 43000, ContainerPort: 8080, MeshIPs: []string{"100.64.1.2"}},
		},
	}

	got := d.generateHAProxyCfg(cfg)

	if strings.Contains(got, "server primary") {
		t.Errorf("expected mesh backend, not fallback \"server primary\" line:\n%s", got)
	}
	if strings.Contains(got, "balance roundrobin") {
		t.Errorf("single mesh IP should not emit \"balance roundrobin\":\n%s", got)
	}
	if !strings.Contains(got, "server mesh0 100.64.1.2:8080 check") {
		t.Errorf("expected \"server mesh0 100.64.1.2:8080 check\" line, got:\n%s", got)
	}
}

// TestGenerateHAProxyCfgMultipleMeshIPs checks that a backend with several
// known mesh IPs (a replica group) emits "balance roundrobin" plus one
// "server meshN" line per candidate, HAProxy's native round-robin LB.
func TestGenerateHAProxyCfgMultipleMeshIPs(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{
		Backends: []ingresscfg.Backend{
			{
				ID: "web", NodeDataIP: "10.0.0.5", SystemPort: 43000, ContainerPort: 8080,
				MeshIPs: []string{"100.64.1.2", "100.64.2.3", "100.64.3.4"},
			},
		},
	}

	got := d.generateHAProxyCfg(cfg)

	if !strings.Contains(got, "balance roundrobin") {
		t.Errorf("expected \"balance roundrobin\" for multiple mesh IPs, got:\n%s", got)
	}
	for i, ip := range []string{"100.64.1.2", "100.64.2.3", "100.64.3.4"} {
		want := "server mesh" + strconv.Itoa(i) + " " + ip + ":8080 check"
		if !strings.Contains(got, want) {
			t.Errorf("expected %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "server primary") {
		t.Errorf("did not expect a fallback \"server primary\" line:\n%s", got)
	}
}

func TestGenerateHAProxyCfgUnavailableReplicaGroup(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{Backends: []ingresscfg.Backend{{
		ID: "web", Host: "web.example.com", SystemPort: 43000, Unavailable: true,
	}}}
	block := backendBlock(t, d.generateHAProxyCfg(cfg), "be_web")
	if !strings.Contains(block, "http-request deny deny_status 503") || strings.Contains(block, "server primary") {
		t.Fatalf("unavailable group has a fallback backend: %s", block)
	}
}

// TestGenerateHAProxyCfgMixedBackends confirms no cross-contamination when one
// config has both a mesh-routed backend and a fallback backend: each backend
// stanza must only contain its own server lines.
func TestGenerateHAProxyCfgMixedBackends(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{
		Backends: []ingresscfg.Backend{
			{ID: "mesh-app", Host: "mesh.example.com", NodeDataIP: "10.0.0.5", SystemPort: 43000, ContainerPort: 8080, MeshIPs: []string{"100.64.1.2"}},
			{ID: "fallback-app", Host: "fallback.example.com", NodeDataIP: "10.0.0.9", SystemPort: 43001},
		},
	}

	got := d.generateHAProxyCfg(cfg)

	meshBlock := backendBlock(t, got, "be_mesh_app")
	if !strings.Contains(meshBlock, "server mesh0 100.64.1.2:8080 check") {
		t.Errorf("mesh-app backend missing mesh server line:\n%s", meshBlock)
	}
	if strings.Contains(meshBlock, "10.0.0.5:43000") {
		t.Errorf("mesh-app backend should not contain the fallback address:\n%s", meshBlock)
	}

	fallbackBlock := backendBlock(t, got, "be_fallback_app")
	if !strings.Contains(fallbackBlock, "server primary 10.0.0.9:43001 check") {
		t.Errorf("fallback-app backend missing fallback server line:\n%s", fallbackBlock)
	}
	if strings.Contains(fallbackBlock, "100.64.1.2") {
		t.Errorf("fallback-app backend should not contain the mesh IP:\n%s", fallbackBlock)
	}
}

// backendBlock extracts the "backend <name>\n...\n\n" stanza from a generated
// haproxy.cfg for targeted assertions.
func backendBlock(t *testing.T, cfg, name string) string {
	t.Helper()
	marker := "backend " + name + "\n"
	start := strings.Index(cfg, marker)
	if start < 0 {
		t.Fatalf("backend %q not found in:\n%s", name, cfg)
	}
	rest := cfg[start+len(marker):]
	end := strings.Index(rest, "\n\n")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

func TestGenerateHAProxyCfgAnswersACMEChallengeBeforeRedirect(t *testing.T) {
	d := newTestDaemon()
	token := "tok" + strings.Repeat("A", 40)
	auth := token + "." + strings.Repeat("B", 43)
	cfg := ingresscfg.Config{
		Backends:       []ingresscfg.Backend{{ID: "secure", Host: "secure.example.com", TLSCert: "cert", TLSKey: "key"}},
		ACMEChallenges: []ingresscfg.ACMEChallenge{{Host: "Secure.Example.com", Token: token, KeyAuth: auth}},
	}
	http := frontendBlock(t, d.generateHAProxyCfg(cfg), "fe_http")
	answer := "http-request return status 200 content-type text/plain string \"" + auth + "\" if acme_h0 acme_p0"
	redirect := "http-request redirect scheme https"
	if !strings.Contains(http, answer) || !strings.Contains(http, "acl acme_p0 path /.well-known/acme-challenge/"+token) || !strings.Contains(http, "acl acme_h0 hdr(host),field(1,:),lower -i secure.example.com") {
		t.Fatalf("challenge is not answered:\n%s", http)
	}
	if strings.Index(http, answer) > strings.Index(http, redirect) {
		t.Fatalf("the challenge must be answered before the HTTPS redirect:\n%s", http)
	}
	if strings.Contains(frontendBlock(t, d.generateHAProxyCfg(cfg), "fe_https"), "acme") {
		t.Fatal("challenges belong on the plain HTTP listener only")
	}
}

func TestGenerateHAProxyCfgDropsMalformedACMEChallenge(t *testing.T) {
	d := newTestDaemon()
	cfg := ingresscfg.Config{ACMEChallenges: []ingresscfg.ACMEChallenge{
		{Host: "a.example.com", Token: "tok", KeyAuth: "\"\nhttp-request allow"},
		{Host: "*.example.com", Token: strings.Repeat("a", 43), KeyAuth: strings.Repeat("a", 43) + "." + strings.Repeat("b", 43)},
	}}
	if got := d.generateHAProxyCfg(cfg); strings.Contains(got, "acme") || strings.Contains(got, "http-request allow") {
		t.Fatalf("malformed challenge reached the HAProxy config:\n%s", got)
	}
}

func TestGenerateHAProxyCfgWorkloadTLS(t *testing.T) {
	d := newTestDaemon()
	backend := ingresscfg.Backend{ID: "shop", NodeDataIP: "10.0.0.5", SystemPort: 43000, ContainerPort: 8080,
		MeshIPs: []string{"100.64.1.2"}, TLSName: "shop.wl.internal"}

	got := d.generateHAProxyCfg(ingresscfg.Config{ClientCert: "abc", Backends: []ingresscfg.Backend{backend}})
	for _, want := range []string{"server mesh0 100.64.1.2:8080 check ssl crt ", "mtls/client.pem", "verify required verifyhost shop.wl.internal", "check-sni shop.wl.internal"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// Without an identity, or with a name that could change the line, the
	// route is refused rather than dialled in plaintext.
	bad := backend
	bad.TLSName = "shop.wl.internal verify none"
	for name, cfg := range map[string]ingresscfg.Config{
		"no identity": {Backends: []ingresscfg.Backend{backend}},
		"bad name":    {ClientCert: "abc", Backends: []ingresscfg.Backend{bad}},
	} {
		got := d.generateHAProxyCfg(cfg)
		if !strings.Contains(got, "http-request deny deny_status 503") || strings.Contains(got, "100.64.1.2") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
