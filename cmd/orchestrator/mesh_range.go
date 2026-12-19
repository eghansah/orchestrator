package main

import (
	"fmt"
	"io"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	internraft "github.com/eghansah/orchestrator/internal/raft"
)

// hostConflicts is replaced in tests, which cannot control this machine's networks.
var hostConflicts = meshcidr.HostConflicts

// meshRangeClash means the chosen mesh range overlaps a network this host uses.
type meshRangeClash struct{ text string }

func (e *meshRangeClash) Error() string { return e.text }

// ensureMeshRange sets the cluster's mesh range before the first node gets a
// mesh subnet, so a new cluster starts on the range chosen for it (want, or
// meshcidr.Default) and not on the one clusters used before it was settable.
//
// Once any node has a subnet the range is left alone: moving it would renumber
// running nodes. It is called on the leader before a node with the mesh
// registers, and refuses a range that overlaps this host's networks.
func ensureMeshRange(peer *internraft.Peer, want string) error {
	st := peer.State()
	for _, n := range st.Nodes {
		if n.MeshSubnet != "" {
			return nil
		}
	}
	if want == "" {
		want = meshcidr.Default
	}
	p, err := meshcidr.Parse(want)
	if err != nil {
		return &meshRangeClash{text: err.Error()}
	}
	if conflicts := hostConflicts(p); len(conflicts) > 0 {
		return &meshRangeClash{text: meshcidr.Describe(p, conflicts)}
	}
	if st.MeshCIDR == p.String() {
		return nil
	}
	_, err = peer.SetMeshCIDR(want)
	return err
}

// checkMeshCIDRCommand implements --check-mesh-cidr: it prints what a range
// overlaps on this host and returns the exit code (0 clear, 1 clash or invalid).
func checkMeshCIDRCommand(cidr string, stdout, stderr io.Writer) int {
	p, err := meshcidr.Parse(cidr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if conflicts := hostConflicts(p); len(conflicts) > 0 {
		fmt.Fprintln(stderr, meshcidr.Describe(p, conflicts))
		return 1
	}
	fmt.Fprintf(stdout, "%s overlaps no network this host uses\n", p)
	return 0
}
