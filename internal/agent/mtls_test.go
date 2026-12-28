package agent

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/eghansah/orchestrator/internal/nerdctl"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

type noProxies struct{ ProxyRuntime }

func (noProxies) ListContainers(context.Context) ([]types.ActualContainer, error) { return nil, nil }
func (noProxies) Proxies() []nerdctl.Proxy                                        { return nil }
func (noProxies) RemoveProxy(context.Context, string, *nerdctl.PrivateNetwork) error {
	return nil
}

// A replica that has left the node must not leave its key behind, even when no
// proxy container remains to point at it.
func TestSyncRemovesCredentialsOfAReplicaThatLeft(t *testing.T) {
	dir := t.TempDir()
	state := internraft.ClusterState{Workloads: map[string]types.Workload{
		"a": {ID: "a", NodeID: "n1", Container: &types.ContainerSpec{Name: "stays"}},
		"b": {ID: "b", NodeID: "n2", Container: &types.ContainerSpec{Name: "moved"}},
	}}
	m := NewMTLSManager(noProxies{}, MTLSOptions{NodeID: "n1", DataDir: dir, Pool: netip.MustParsePrefix("10.231.0.0/16"),
		State:  func() internraft.ClusterState { return state },
		Actual: func() map[string]types.ActualWorkloadState { return nil }})
	key := func(app string) string { return filepath.Join(dir, "mtls", "replicas", app, "config", "workload.pem") }
	for _, app := range []string{"stays", "moved", "removed"} {
		if err := writeFile(key(app), []byte("key")); err != nil {
			t.Fatal(err)
		}
	}
	m.disk.Slots["moved"] = 0

	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	for app, kept := range map[string]bool{"stays": true, "moved": false, "removed": false} {
		if _, err := os.Stat(key(app)); (err == nil) != kept {
			t.Errorf("%s: key kept = %v, want %v", app, err == nil, kept)
		}
	}
	if _, ok := m.disk.Slots["moved"]; ok {
		t.Error("the subnet of a replica that left was not freed")
	}
}
