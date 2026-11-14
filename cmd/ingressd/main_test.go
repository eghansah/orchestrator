package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/ingresscfg"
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
