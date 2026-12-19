package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// meshConsole stands in for the web console's mesh endpoints.
type meshConsole struct {
	mu       sync.Mutex
	posts    []map[string]any
	statuses []string // subnets this node reports, one per status call; the last repeats
	calls    int
	current  string
}

func newMeshConsole(t *testing.T, current string, statuses ...string) (*meshConsole, string) {
	t.Helper()
	m := &meshConsole{statuses: statuses, current: current}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	return m, srv.URL
}

func (m *meshConsole) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case r.URL.Path == "/api/mesh/cidr" && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		m.posts = append(m.posts, body)
		dry, _ := body["dry_run"].(bool)
		requested, _ := body["cidr"].(string)
		out := map[string]any{"cidr": m.current, "requested": requested, "dry_run": dry, "changed": !dry && requested != m.current,
			"nodes": []map[string]any{
				{"id": "n1", "subnet": "100.64.0.0/24", "addr": "100.64.0.1", "new_subnet": "172.28.0.0/24", "new_addr": "172.28.0.1", "self": true},
				{"id": "n2", "subnet": "100.64.1.0/24", "addr": "100.64.1.1", "new_subnet": "172.28.1.0/24", "new_addr": "172.28.1.1"},
			}}
		if requested == m.current {
			out["nodes"] = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.URL.Path == "/api/mesh/status":
		i := m.calls
		if i >= len(m.statuses) {
			i = len(m.statuses) - 1
		}
		m.calls++
		subnet := m.statuses[i]
		_ = json.NewEncoder(w).Encode(map[string]any{"node": "n1", "enabled": true, "subnet": subnet, "gateway": "x",
			"network": map[string]any{"ok": strings.HasPrefix(subnet, "172.28.")}})
	default:
		http.NotFound(w, r)
	}
}

func (m *meshConsole) sent() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any(nil), m.posts...)
}

func TestMeshSetCIDRWithYesChecksThenApplies(t *testing.T) {
	m, base := newMeshConsole(t, "100.64.0.0/10", "100.64.0.0/24")
	meshSetCmd(base, []string{"172.28.0.0/16", "--yes"})
	posts := m.sent()
	if len(posts) != 2 || posts[0]["dry_run"] != true || posts[1]["dry_run"] != false || posts[1]["cidr"] != "172.28.0.0/16" {
		t.Fatalf("requests: %+v", posts)
	}
}

func TestMeshSetCIDRToTheCurrentRangeDoesNothing(t *testing.T) {
	m, base := newMeshConsole(t, "172.28.0.0/16", "172.28.0.0/24")
	meshSetCmd(base, []string{"172.28.0.0/16", "--yes"})
	if posts := m.sent(); len(posts) != 1 || posts[0]["dry_run"] != true {
		t.Fatalf("an unchanged range was applied: %+v", posts)
	}
}

func TestMeshSetCIDRWaitReturnsOnceThisNodeHasMoved(t *testing.T) {
	// The node reports its old subnet twice, then the new one.
	m, base := newMeshConsole(t, "100.64.0.0/10", "100.64.0.0/24", "100.64.0.0/24", "172.28.0.0/24")
	start := time.Now()
	meshSetCmd(base, []string{"172.28.0.0/16", "--yes", "--wait", "--timeout", "30s"})
	m.mu.Lock()
	calls := m.calls
	m.mu.Unlock()
	if calls != 3 {
		t.Fatalf("status was asked %d times, want 3 (two old, then the new subnet)", calls)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatal("waited far longer than the node took")
	}
}

// Run in a child process, because a plan without --yes exits.
func TestMeshSetCIDRHelper(t *testing.T) {
	if os.Getenv("CTL_MESH_HELPER") != "1" {
		t.Skip("helper for the tests below")
	}
	meshCmd(os.Getenv("CTL_MESH_BASE"), strings.Fields(os.Getenv("CTL_MESH_ARGS")))
}

func runMeshHelper(t *testing.T, base, args string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=TestMeshSetCIDRHelper")
	cmd.Env = append(os.Environ(), "CTL_MESH_HELPER=1", "CTL_MESH_BASE="+base, "CTL_MESH_ARGS="+args)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return string(out), code
}

func TestMeshSetCIDRWithoutYesOnlyShowsThePlan(t *testing.T) {
	m, base := newMeshConsole(t, "100.64.0.0/10", "100.64.0.0/24")
	out, code := runMeshHelper(t, base, "set-cidr 172.28.0.0/16")
	if code != exitUsage {
		t.Fatalf("exit %d, want %d:\n%s", code, exitUsage, out)
	}
	for _, want := range []string{"100.64.0.0/10 to 172.28.0.0/16", "n1 (this node)", "100.64.0.0/24", "172.28.0.0/24", "172.28.1.0/24", "Run again with --yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if posts := m.sent(); len(posts) != 1 || posts[0]["dry_run"] != true {
		t.Fatalf("a plan without --yes changed something: %+v", posts)
	}
}

func TestMeshSetCIDRWaitTimesOutWithTheWaitingExitCode(t *testing.T) {
	_, base := newMeshConsole(t, "100.64.0.0/10", "100.64.0.0/24") // never moves
	out, code := runMeshHelper(t, base, "set-cidr 172.28.0.0/16 --yes --wait --timeout 2s")
	if code != exitWaiting || !strings.Contains(out, "has not finished moving to 172.28.0.0/24") {
		t.Fatalf("exit %d, want %d:\n%s", code, exitWaiting, out)
	}
}

func TestMeshSetCIDRNeedsARange(t *testing.T) {
	_, base := newMeshConsole(t, "100.64.0.0/10", "100.64.0.0/24")
	if _, code := runMeshHelper(t, base, "set-cidr"); code != exitUsage {
		t.Fatalf("exit %d, want %d", code, exitUsage)
	}
}
