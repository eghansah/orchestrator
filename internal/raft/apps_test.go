package raft

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestAppsSurviveASnapshot(t *testing.T) {
	f := newFSM()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	apply(t, f, cmdCreateRelease, releaseCreate{App: "shop", Release: types.Release{Image: "a@sha256:x", CreatedAt: now,
		Manifest: types.AppManifest{Name: "shop", Image: "a:1", Env: map[string]string{"K": "v"}}}})
	apply(t, f, cmdUpdateRelease, releaseUpdate{App: "shop", Number: 1, From: types.ReleasePending,
		To: types.ReleaseDeploying, Deadline: now.Add(time.Minute), At: now})

	got := restore(t, f).State().Apps["shop"]
	r, busy := got.InFlight()
	if !busy || r.Status != types.ReleaseDeploying || !r.Deadline.Equal(now.Add(time.Minute)) ||
		r.Manifest.Env["K"] != "v" || r.Image != "a@sha256:x" || got.LastNumber != 1 {
		t.Fatalf("restored %+v", got)
	}
}

func apply(t *testing.T, f *fsm, c cmdType, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := json.Marshal(command{Type: c, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if err, ok := f.Apply(&raft.Log{Data: cmd}).(error); ok {
		t.Fatal(err)
	}
}

func restore(t *testing.T, src *fsm) *fsm {
	t.Helper()
	snap, err := src.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	dst := newFSM()
	if err := dst.Restore(io.NopCloser(bytes.NewReader(snap.(*fsmSnapshot).data))); err != nil {
		t.Fatal(err)
	}
	return dst
}
