package raft

import (
	"errors"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

func startInmemPeer(t *testing.T) *Peer {
	t.Helper()
	p, err := NewInmemPeer("n1")
	if err != nil {
		t.Fatalf("start peer: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown() })
	return p
}

func TestPeerApplyReturnsFSMRejection(t *testing.T) {
	p := startInmemPeer(t)

	if err := p.ApplyService(types.Service{ID: "s1", Name: "api", ContainerFQDN: "app", ContainerPort: 80}); err != nil {
		t.Fatalf("first service: %v", err)
	}
	err := p.ApplyService(types.Service{ID: "s2", Name: "api", ContainerFQDN: "app2", ContainerPort: 81})
	if err == nil {
		t.Fatal("duplicate service name accepted")
	}
	if !IsRejected(err) {
		t.Fatalf("IsRejected(%v) = false, want true", err)
	}
	if _, ok := p.State().Services["s2"]; ok {
		t.Fatal("rejected service present in state")
	}
	if got := p.State().Services["s1"].ContainerFQDN; got != "app" {
		t.Fatalf("existing service changed by rejected command: fqdn = %q", got)
	}
}

func TestPeerApplyRejectsConflictingCronClaim(t *testing.T) {
	p := startInmemPeer(t)
	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

	if err := p.ClaimCronFiring(types.CronFiring{ID: "f1", JobID: "j1", ScheduledAt: at, Status: types.FiringClaimed}); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	err := p.ClaimCronFiring(types.CronFiring{ID: "f2", JobID: "j1", ScheduledAt: at, Status: types.FiringClaimed})
	if !IsRejected(err) {
		t.Fatalf("conflicting claim: err = %v, want rejection", err)
	}
	if _, ok := p.State().CronFirings["f2"]; ok {
		t.Fatal("rejected claim present in state")
	}
}

func TestPeerApplyLeadershipFailureIsNotRejection(t *testing.T) {
	p := startInmemPeer(t)
	if err := p.Shutdown(); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	err := p.ApplyService(types.Service{ID: "s1", Name: "api"})
	if err == nil {
		t.Fatal("apply on a shut-down peer succeeded")
	}
	if IsRejected(err) {
		t.Fatalf("leadership failure reported as FSM rejection: %v", err)
	}
	var rejected *RejectedError
	if errors.As(err, &rejected) {
		t.Fatal("errors.As matched RejectedError for a leadership failure")
	}
}
