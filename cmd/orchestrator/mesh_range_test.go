package main

import (
	"bytes"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func leaderPeer(t *testing.T) *internraft.Peer {
	t.Helper()
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	deadline := time.Now().Add(10 * time.Second)
	for !peer.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("never became leader")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return peer
}

func noConflicts(t *testing.T) {
	t.Helper()
	old := hostConflicts
	hostConflicts = func(netip.Prefix) []meshcidr.HostNet { return nil }
	t.Cleanup(func() { hostConflicts = old })
}

func TestANewClusterGetsTheDefaultRangeBeforeItsFirstSubnet(t *testing.T) {
	noConflicts(t)
	peer := leaderPeer(t)
	if err := ensureMeshRange(peer, ""); err != nil {
		t.Fatal(err)
	}
	if got := peer.State().MeshCIDR; got != meshcidr.Default {
		t.Fatalf("range %q, want %q", got, meshcidr.Default)
	}
	if err := peer.RegisterNode(types.Node{ID: "leader", Address: "a:1", Status: types.NodeHealthy}); err != nil {
		t.Fatal(err)
	}
	if got := peer.State().Nodes["leader"].MeshSubnet; got != "172.29.0.0/24" {
		t.Fatalf("first node got %s", got)
	}
}

func TestAChosenRangeWins(t *testing.T) {
	noConflicts(t)
	peer := leaderPeer(t)
	if err := ensureMeshRange(peer, "172.28.0.0/16"); err != nil {
		t.Fatal(err)
	}
	if got := peer.State().MeshCIDR; got != "172.28.0.0/16" {
		t.Fatalf("range %q", got)
	}
}

func TestARunningMeshIsNeverRenumbered(t *testing.T) {
	noConflicts(t)
	peer := leaderPeer(t)
	// A cluster that started on the old range, with a node already holding a subnet.
	if err := peer.RegisterNode(types.Node{ID: "leader", Address: "a:1", Status: types.NodeHealthy}); err != nil {
		t.Fatal(err)
	}
	if err := ensureMeshRange(peer, "172.28.0.0/16"); err != nil {
		t.Fatal(err)
	}
	st := peer.State()
	if st.MeshCIDR != meshcidr.Legacy || st.Nodes["leader"].MeshSubnet != "100.64.0.0/24" {
		t.Fatalf("a node's subnet moved: range %q, subnet %s", st.MeshCIDR, st.Nodes["leader"].MeshSubnet)
	}
}

func TestARangeThatOverlapsTheHostIsRefused(t *testing.T) {
	old := hostConflicts
	hostConflicts = func(p netip.Prefix) []meshcidr.HostNet {
		return []meshcidr.HostNet{{What: `interface "tailscale0"`, Prefix: netip.MustParsePrefix("172.29.4.0/24")}}
	}
	t.Cleanup(func() { hostConflicts = old })
	peer := leaderPeer(t)

	err := ensureMeshRange(peer, "")
	var clash *meshRangeClash
	if !errors.As(err, &clash) {
		t.Fatalf("error %v, want a *meshRangeClash", err)
	}
	for _, want := range []string{"172.29.0.0/16", `interface "tailscale0" is on 172.29.4.0/24`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q:\n%v", want, err)
		}
	}
	if got := peer.State().MeshCIDR; got != meshcidr.Legacy {
		t.Fatalf("a refused range was stored: %q", got)
	}
}

func TestAnInvalidRangeIsRefused(t *testing.T) {
	noConflicts(t)
	peer := leaderPeer(t)
	var clash *meshRangeClash
	if err := ensureMeshRange(peer, "172.29.0.0/30"); !errors.As(err, &clash) {
		t.Fatalf("error %v, want a *meshRangeClash", err)
	}
}

func TestCheckMeshCIDRCommand(t *testing.T) {
	old := hostConflicts
	t.Cleanup(func() { hostConflicts = old })
	hostConflicts = func(netip.Prefix) []meshcidr.HostNet { return nil }
	var out, errOut bytes.Buffer
	if code := checkMeshCIDRCommand("172.29.0.0/16", &out, &errOut); code != 0 || !strings.Contains(out.String(), "overlaps no network") {
		t.Fatalf("clear range: code %d, out %q, err %q", code, out.String(), errOut.String())
	}
	hostConflicts = func(netip.Prefix) []meshcidr.HostNet {
		return []meshcidr.HostNet{{What: `interface "eth0"`, Prefix: netip.MustParsePrefix("172.29.1.0/24")}}
	}
	out.Reset()
	errOut.Reset()
	if code := checkMeshCIDRCommand("172.29.0.0/16", &out, &errOut); code != 1 || !strings.Contains(errOut.String(), `interface "eth0"`) {
		t.Fatalf("clashing range: code %d, err %q", code, errOut.String())
	}
	errOut.Reset()
	if code := checkMeshCIDRCommand("nonsense", &out, &errOut); code != 1 || errOut.Len() == 0 {
		t.Fatalf("invalid range: code %d, err %q", code, errOut.String())
	}
}

func TestANodeKeepsItsMeshNetworkRatherThanMoveOntoARealOne(t *testing.T) {
	spec := nerdctl.MeshNetworkSpec{Name: "mesh0", Subnet: "172.28.0.0/24", Gateway: "172.28.0.1", MeshCIDR: "172.28.0.0/16"}
	moved := nerdctl.MeshDrift{"subnet is not 172.28.0.0/24", "route 172.28.0.0/16 via 172.28.0.1 missing"}
	clash := func(netip.Prefix) []meshcidr.HostNet {
		return []meshcidr.HostNet{{What: `interface "eth0"`, Prefix: netip.MustParsePrefix("172.28.9.0/24")}}
	}
	old := hostConflicts
	t.Cleanup(func() { hostConflicts = old })

	hostConflicts = clash
	err := rangeMoveRefused(spec, true, moved)
	if err == nil {
		t.Fatal("moved onto a range that overlaps this host")
	}
	for _, want := range []string{"keeps its current one", `interface "eth0" is on 172.28.9.0/24`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q:\n%v", want, err)
		}
	}
	// Not a move of the range: an MTU repair on a host that already overlaps (a
	// cluster still on 100.64.0.0/10 beside Tailscale) must still go ahead.
	if err := rangeMoveRefused(spec, true, nerdctl.MeshDrift{"MTU is 1500, want 1380"}); err != nil {
		t.Errorf("an MTU repair was held back: %v", err)
	}
	// A network that does not exist yet is created, with only a warning to follow.
	if err := rangeMoveRefused(spec, false, nil); err != nil {
		t.Errorf("first creation was held back: %v", err)
	}
	// And when nothing overlaps, the move goes ahead.
	hostConflicts = func(netip.Prefix) []meshcidr.HostNet { return nil }
	if err := rangeMoveRefused(spec, true, moved); err != nil {
		t.Errorf("a clear move was held back: %v", err)
	}
	if !movesRange(nerdctl.MeshDrift{"gateway is 1.1.1.1, want 2.2.2.2"}) || movesRange(nil) {
		t.Error("movesRange misclassifies the drift")
	}
}
