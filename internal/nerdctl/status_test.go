package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// Status strings as printed by nerdctl 2.3 `ps --format '{{json .}}'`.
func TestParsePSStatus(t *testing.T) {
	cases := []struct {
		status string
		state  string
		code   int
	}{
		{"Up", types.StateRunning, 0},
		{"Up 5 minutes", types.StateRunning, 0},
		{"Up 2 hours (Paused)", "paused", 0},
		{"Exited (3) 2 seconds ago", types.StateExited, 3},
		{"Exited (0) 1 minute ago", types.StateExited, 0},
		{"Created", "created", 0},
		{"Restarting (1) 3 seconds ago", "restarting", 0},
		{"something new", "", 0},
	}
	for _, tc := range cases {
		state, code := parsePSStatus(tc.status)
		if state != tc.state || code != tc.code {
			t.Errorf("parsePSStatus(%q) = %q, %d; want %q, %d", tc.status, state, code, tc.state, tc.code)
		}
	}
}

// ComposePS lists exited services too (ps -a) and reads nerdctl 2.x's
// State/ExitCode fields, which come without a Status field.
func TestComposePSReportsExitedServices(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	out := `[{"ID":"aaa","Name":"stk-a-1","Project":"stk","Service":"a","State":"running","ExitCode":0},` +
		`{"ID":"bbb","Name":"stk-b-1","Project":"stk","Service":"b","State":"exited","ExitCode":2}]`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> \""+log+"\"\nprintf '%s' '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
	stackDir := filepath.Join(c.dataDir, "stacks", "stk")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "docker-compose.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	svcs, err := c.ComposePS(context.Background(), "stk")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(t, log), " ps -a --format json") {
		t.Errorf("compose ps not run with -a; calls:\n%s", calls(t, log))
	}
	if len(svcs) != 2 {
		t.Fatalf("got %d services, want 2", len(svcs))
	}
	if a := svcs[0]; a.State != types.StateRunning || a.Status != "running" || a.ComposeService != "a" {
		t.Errorf("service a = %+v", a)
	}
	if b := svcs[1]; b.State != types.StateExited || b.ExitCode != 2 || b.Status != "exited (2)" {
		t.Errorf("service b = %+v", b)
	}
}
