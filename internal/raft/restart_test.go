package raft

import (
	"io"
	"testing"

	"github.com/hashicorp/raft"
)

// The service unit keeps --bootstrap, so a restart bootstraps over existing state.
func TestBootstrapOnExistingStateStarts(t *testing.T) {
	store := raft.NewInmemStore()
	snaps := raft.NewInmemSnapshotStore()
	for start := 1; start <= 2; start++ {
		rc := raft.DefaultConfig()
		rc.LocalID = "n1"
		rc.LogOutput = io.Discard
		addr, transport := raft.NewInmemTransport("n1")
		p, err := startPeer(Config{NodeID: "n1", BindAddr: string(addr), Bootstrap: true}, rc, newFSM(), store, store, snaps, transport)
		if err != nil {
			t.Fatalf("start %d: %v", start, err)
		}
		if err := p.Shutdown(); err != nil {
			t.Fatalf("shutdown %d: %v", start, err)
		}
	}
}
