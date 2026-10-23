package raft

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestHeadlessServicePersistsAndRejectsDuplicateNames(t *testing.T) {
	p := startInmemPeer(t)
	hs := types.HeadlessService{ID: "h1", Name: "payments-internal", ContainerPort: 8080,
		Target: types.HeadlessTarget{WorkloadID: "pay", Selection: types.HeadlessReplica, ReplicaIndex: 2}}
	if err := p.ApplyHeadlessService(hs); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyHeadlessService(types.HeadlessService{ID: "h2", Name: "Payments-Internal"}); !IsRejected(err) {
		t.Fatalf("duplicate alias: %v", err)
	}
	// Restart: a snapshot restored into a fresh FSM keeps the typed target.
	data, err := json.Marshal(p.State())
	if err != nil {
		t.Fatal(err)
	}
	f := newFSM()
	if err := f.Restore(io.NopCloser(bytes.NewReader(data))); err != nil {
		t.Fatal(err)
	}
	if got := f.State().HeadlessServices["h1"]; got.Target != hs.Target || got.Name != hs.Name {
		t.Fatalf("restored %+v", got)
	}
	if err := p.RemoveHeadlessService("h1"); err != nil || len(p.State().HeadlessServices) != 0 {
		t.Fatalf("remove: %v", err)
	}
}
