package main

import (
	"bytes"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func TestPrintDoctorShowsFixesOnlyForProblems(t *testing.T) {
	resp := &gen.RunDoctorResponse{NodeId: "n1", Checks: []*gen.DoctorCheck{
		{Id: "registry", Subject: "ghcr.io/acme/api:v1", Status: "pass", Scope: "cluster", Message: "pull works with login ghcr", Next: []string{"never shown"}},
		{Id: "proxy-protocol", Subject: "ingressd 127.0.0.1:8080", Status: "fail", Scope: "external",
			Message: "ingressd accepts plain HTTP\nsecond line", Next: []string{"remove send-proxy from /etc/haproxy/haproxy.cfg"}},
		{Id: "openbao", Subject: "OpenBao", Status: "skip", Scope: "cluster", Message: "not configured"},
		{Id: "acme", Subject: "app.example.com", Status: "warn", Scope: "external", Message: "reachable", Next: []string{"re-run"}},
	}}
	var out bytes.Buffer
	printDoctor(&out, resp)
	text := out.String()
	for _, want := range []string{
		"Checked from node n1",
		"[PASS] ghcr.io/acme/api:v1: pull works with login ghcr",
		"[FAIL] ingressd 127.0.0.1:8080: ingressd accepts plain HTTP (outside the cluster)",
		"       second line",
		"→ remove send-proxy from /etc/haproxy/haproxy.cfg",
		"[SKIP] OpenBao", "[WARN] app.example.com", "→ re-run",
		"1 passed, 1 failed, 1 warning, 1 skipped",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "never shown") {
		t.Error("a fix was listed for a passing check")
	}
}
