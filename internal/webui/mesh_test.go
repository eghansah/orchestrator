package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/pkg/types"
)

func meshReq(t *testing.T, s *Server, h http.HandlerFunc, body string) (int, meshCIDRJSON, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	w := httptest.NewRecorder()
	h(w, req)
	var out meshCIDRJSON
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

// meshServer is a test server whose cluster has these nodes on the mesh.
func meshServer(t *testing.T, ids ...string) *Server {
	t.Helper()
	s := newTestServer(t)
	for _, id := range ids {
		if err := s.peer.RegisterNode(types.Node{ID: id, Address: id + ":7946", Status: types.NodeHealthy, ProtocolVersion: types.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
	}
	old := meshHostConflicts
	meshHostConflicts = func(netip.Prefix) []meshcidr.HostNet { return nil }
	t.Cleanup(func() { meshHostConflicts = old })
	return s
}

func TestMeshCIDRShowsTheRangeAndEachNodesSubnet(t *testing.T) {
	s := meshServer(t, "n1", "n2")
	w := httptest.NewRecorder()
	s.handleGetMeshCIDR(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var got meshCIDRJSON
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.CIDR != meshcidr.Legacy || got.Default != meshcidr.Default || got.Capacity != 16384 {
		t.Fatalf("range %q default %q capacity %d", got.CIDR, got.Default, got.Capacity)
	}
	if len(got.Nodes) != 2 || got.Nodes[0].ID != "n1" || !got.Nodes[0].Self || got.Nodes[1].Self || got.Nodes[0].Subnet != "100.64.0.0/24" {
		t.Fatalf("nodes = %+v", got.Nodes)
	}
}

func TestDryRunShowsTheMoveAndChangesNothing(t *testing.T) {
	s := meshServer(t, "n1", "n2")
	code, out, body := meshReq(t, s, s.handleSetMeshCIDR, `{"cidr":"172.28.0.0/16","dry_run":true}`)
	if code != http.StatusOK || !out.DryRun || out.Changed {
		t.Fatalf("%d %s", code, body)
	}
	if out.Requested != "172.28.0.0/16" || len(out.Nodes) != 2 ||
		out.Nodes[0].Subnet != "100.64.0.0/24" || out.Nodes[0].NewSubnet != "172.28.0.0/24" || out.Nodes[0].NewAddr != "172.28.0.1" ||
		out.Nodes[1].NewSubnet != "172.28.1.0/24" {
		t.Fatalf("plan = %+v", out)
	}
	if got := s.peer.State().MeshCIDR; got != meshcidr.Legacy {
		t.Fatalf("a dry run changed the range to %q", got)
	}
}

func TestSettingTheRangeMovesEveryNodeAndIsIdempotent(t *testing.T) {
	s := meshServer(t, "n1", "n2")
	code, out, body := meshReq(t, s, s.handleSetMeshCIDR, `{"cidr":"172.28.0.0/16"}`)
	if code != http.StatusOK || !out.Changed {
		t.Fatalf("%d %s", code, body)
	}
	st := s.peer.State()
	if st.MeshCIDR != "172.28.0.0/16" || st.Nodes["n1"].MeshSubnet != "172.28.0.0/24" || st.Nodes["n1"].MeshAddr != "172.28.0.1" ||
		st.Nodes["n2"].MeshSubnet != "172.28.1.0/24" {
		t.Fatalf("state: range %q, n1 %s, n2 %s", st.MeshCIDR, st.Nodes["n1"].MeshSubnet, st.Nodes["n2"].MeshSubnet)
	}
	// Asking for the range it already has is not an error and changes nothing.
	code, out, body = meshReq(t, s, s.handleSetMeshCIDR, `{"cidr":"172.28.0.0/16"}`)
	if code != http.StatusOK || out.Changed || len(out.Nodes) != 2 || out.Nodes[0].NewSubnet != "" {
		t.Fatalf("repeat: %d %s", code, body)
	}
}

func TestSettingTheRangeRefusesWhatCannotWork(t *testing.T) {
	s := meshServer(t, "n1", "n2", "n3")
	for name, c := range map[string]struct {
		body string
		code int
		want string
	}{
		"not a range":    {`{"cidr":"nonsense"}`, 400, "use a form like"},
		"too small":      {`{"cidr":"172.28.0.0/25"}`, 400, "too small"},
		"the whole /8":   {`{"cidr":"172.0.0.0/8"}`, 400, "too large"},
		"reserved":       {`{"cidr":"127.0.0.0/16"}`, 400, "loopback"},
		"holds 1, has 3": {`{"cidr":"172.28.0.0/24"}`, 409, "exhausted"},
		"bad body":       {`not json`, 400, "invalid request body"},
	} {
		code, _, body := meshReq(t, s, s.handleSetMeshCIDR, c.body)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d containing %q", name, code, body, c.code, c.want)
		}
	}
	if got := s.peer.State().MeshCIDR; got != meshcidr.Legacy {
		t.Fatalf("a refused request changed the range to %q", got)
	}
}

func TestSettingTheRangeRefusesAnOverlapWithThisNodesNetworks(t *testing.T) {
	s := meshServer(t, "n1")
	meshHostConflicts = func(netip.Prefix) []meshcidr.HostNet {
		return []meshcidr.HostNet{{What: `interface "eth0"`, Prefix: netip.MustParsePrefix("172.28.5.0/24")}}
	}
	for _, body := range []string{`{"cidr":"172.28.0.0/16"}`, `{"cidr":"172.28.0.0/16","dry_run":true}`} {
		code, _, got := meshReq(t, s, s.handleSetMeshCIDR, body)
		if code != http.StatusConflict || !strings.Contains(got, `interface \"eth0\" is on 172.28.5.0/24`) {
			t.Errorf("%s: %d %s", body, code, got)
		}
	}
	if s.peer.State().MeshCIDR != meshcidr.Legacy {
		t.Fatal("an overlapping range was applied")
	}
}

func TestMeshStatusWithoutTheMesh(t *testing.T) {
	s := newTestServer(t)
	w := httptest.NewRecorder()
	s.handleMeshStatus(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var got struct {
		Node    string `json:"node"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Node != "n1" || got.Enabled {
		t.Fatalf("%v %s", err, w.Body)
	}
}

// A node that has not been upgraded would drop the new command, so the range
// is not moved until every node has reported a build that knows it.
func TestSettingTheRangeWaitsForEveryNodeToBeUpgraded(t *testing.T) {
	s := meshServer(t, "n1")
	if err := s.peer.RegisterNode(types.Node{ID: "old", Address: "old:7946", Status: types.NodeHealthy, ProtocolVersion: 7}); err != nil {
		t.Fatal(err)
	}
	code, _, body := meshReq(t, s, s.handleSetMeshCIDR, `{"cidr":"172.28.0.0/16"}`)
	if code != http.StatusConflict || !strings.Contains(body, "every node must be upgraded first") || !strings.Contains(body, "old") {
		t.Fatalf("%d %s", code, body)
	}
	if got := s.peer.State().MeshCIDR; got != meshcidr.Legacy {
		t.Fatalf("range %q", got)
	}
}
