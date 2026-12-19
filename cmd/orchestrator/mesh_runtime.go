package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/meshd"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/systemservices"
	"github.com/eghansah/orchestrator/pkg/types"
)

// meshCheckInterval bounds how long network drift (a removed network, a lost
// conflist route, a changed MTU) can go unnoticed once the network was healthy.
// A check is two inspect calls; failures are retried every loop tick.
const meshCheckInterval = 30 * time.Second

// meshRuntime holds this node's locally observed mesh state for diagnostics.
// It is actual state only: nothing here is replicated or desired.
type meshRuntime struct {
	dataDir    string
	listenPort int
	mgr        *meshd.Manager

	mu     sync.Mutex
	status meshd.Status // network part, maintained by meshNetworkLoop
}

func newMeshRuntime(cfg config, mgr *meshd.Manager) *meshRuntime {
	return &meshRuntime{dataDir: cfg.dataDir, listenPort: cfg.meshListenPort, mgr: mgr, status: meshd.Status{Enabled: true}}
}

func (r *meshRuntime) update(fn func(*meshd.Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.status)
}

// Status assembles the full diagnostics snapshot: network reconciliation,
// rendered peer configuration, the RootlessKit UDP mapping and the router's
// own status file. Unobservable components are reported as such.
func (r *meshRuntime) Status() *meshd.Status {
	if r == nil {
		return &meshd.Status{Traffic: meshd.TrafficUnknown}
	}
	r.mu.Lock()
	st := r.status
	st.NetworkDrift = append([]string(nil), st.NetworkDrift...)
	st.PendingCompose = append([]string(nil), st.PendingCompose...)
	r.mu.Unlock()
	now := time.Now()
	if r.mgr != nil {
		st.ExpectedPeers, st.ConfiguredPeers, st.PeerConfig = r.mgr.PeerStatus()
	}
	if prev, ok := readMeshrouterdState(r.dataDir); !ok || prev.RlkPortID == 0 {
		st.UDPForward.Set(errors.New("RootlessKit UDP port is not registered (meshrouterd not started by this node)"), now)
	} else if ok, err := rlkHasUDPPort(xdgRuntimeDir(), prev.RlkPortID, r.listenPort); err != nil {
		st.UDPForward.Set(err, now)
	} else if !ok {
		st.UDPForward.Set(errors.New("RootlessKit no longer lists the WireGuard UDP port mapping"), now)
	} else {
		st.UDPForward.Set(nil, now)
	}
	if router, err := meshd.ReadRouterStatus(meshd.RouterStatusPath(r.dataDir)); err == nil {
		st.Router = &router
		st.RouterStale = now.Sub(router.ObservedAt) > meshd.RouterStatusMaxAge
	}
	st.Traffic = meshd.Verdict(st.Router, st.RouterStale, st.ExpectedPeers, now)
	return &st
}

// meshNetworkLoop waits for the leader to assign this node a mesh subnet,
// then keeps the per-node mesh nerdctl network matching it: on assignment
// changes, on failures (every tick) and every meshCheckInterval, so drift
// after initial success is repaired too. Container attachment and gateway
// DNS are enabled only once the network is correct; the gateway itself is
// assigned by meshrouterd after the first attachment creates the bridge, so
// placement does not wait for it. Compose projects removed by a migration
// are re-upped until restored or no longer desired here.
func meshNetworkLoop(ctx context.Context, peer *internraft.Peer, nc *nerdctl.Client, services *systemservices.Controller, cfg config, rt *meshRuntime, meshDNS bool) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastKey string
	var lastCheck, lastWarn time.Time
	healthy := false
	workloadID := func(project string) (string, bool) { return stackWorkloadID(peer.State(), cfg.nodeID, project) }
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		state := peer.State()
		n, ok := state.Nodes[cfg.nodeID]
		if !ok || n.MeshSubnet == "" {
			rt.update(func(s *meshd.Status) {
				s.Network.Set(errors.New("waiting for the leader to assign a mesh subnet"), time.Now())
			})
			continue
		}
		meshCIDR := state.MeshCIDR
		if meshCIDR == "" {
			meshCIDR = meshcidr.Legacy
		}
		spec := nerdctl.MeshNetworkSpec{Name: meshNetworkName, Subnet: n.MeshSubnet, Gateway: n.MeshAddr, MeshCIDR: meshCIDR, MTU: meshd.DefaultMTU}
		key := n.MeshSubnet + "\x00" + n.MeshAddr + "\x00" + meshCIDR
		if key != lastKey || !healthy || time.Since(lastCheck) >= meshCheckInterval {
			lastCheck = time.Now()
			err := nc.EnsureMeshNetwork(ctx, spec, meshMigrationHooks(cfg, services, workloadID))
			now := time.Now()
			if err != nil {
				healthy = false
				var drift nerdctl.MeshDrift
				if _, d, checkErr := nc.CheckMeshNetwork(ctx, spec); checkErr == nil {
					drift = d
				}
				rt.update(func(s *meshd.Status) {
					s.Subnet, s.Gateway, s.MeshCIDR = spec.Subnet, spec.Gateway, spec.MeshCIDR
					s.Network.Set(err, now)
					s.NetworkDrift = drift
					s.LastError = err.Error()
				})
				// A persistent failure (e.g. an unmanaged container pinning a
				// drifted network) recurs every tick; warn at most once a minute.
				if time.Since(lastWarn) >= time.Minute {
					slog.Warn("ensure mesh network failed", "network", spec.Name, "subnet", spec.Subnet, "err", err)
					lastWarn = time.Now()
				}
				continue
			}
			if meshDNS {
				nc.SetMeshDNS(n.MeshAddr)
			}
			nc.SetMeshNetwork(spec.Name)
			if !healthy || key != lastKey {
				slog.Info("mesh container network enabled",
					"network", spec.Name, "subnet", spec.Subnet, "gateway", spec.Gateway, "mesh_cidr", meshCIDR)
			}
			healthy, lastKey = true, key
			rt.update(func(s *meshd.Status) {
				s.Subnet, s.Gateway, s.MeshCIDR = spec.Subnet, spec.Gateway, spec.MeshCIDR
				s.Network.Set(nil, now)
				s.NetworkDrift = nil
				s.LastReconcile = now
				s.LastError = ""
			})
		}
		pending, err := nc.PendingCompose()
		if err == nil && len(pending) > 0 {
			pending, err = nc.RecoverPendingCompose(ctx, workloadID)
			if err != nil && time.Since(lastWarn) >= time.Minute {
				slog.Warn("compose recovery after mesh migration incomplete; retrying", "pending", pending, "err", err)
				lastWarn = time.Now()
			}
		}
		rt.update(func(s *meshd.Status) {
			s.PendingCompose = pending
			if err != nil {
				s.LastError = err.Error()
			}
		})
	}
}

// stackWorkloadID resolves a compose project to the stack workload Raft
// currently places on nodeID.
func stackWorkloadID(state internraft.ClusterState, nodeID, project string) (string, bool) {
	for id, wl := range state.Workloads {
		if wl.Kind == types.KindStack && wl.Stack != nil && wl.Stack.Name == project && wl.NodeID == nodeID {
			return id, true
		}
	}
	return "", false
}

// meshMigrationHooks lets a mesh network rebuild suspend managed system
// services through their controller (honoring a persisted Stop) and
// recognize system containers started before they carried the label.
func meshMigrationHooks(cfg config, services *systemservices.Controller, workloadID func(string) (string, bool)) nerdctl.MeshMigrationHooks {
	system := map[string]string{}
	if s, ok := readIngressdState(cfg.dataDir); ok && s.ContainerID != "" {
		system[s.ContainerID] = "ingressd"
	}
	if s, ok := readMeshrouterdState(cfg.dataDir); ok && s.ContainerID != "" {
		system[s.ContainerID] = "meshrouterd"
	}
	return nerdctl.MeshMigrationHooks{
		SystemContainers: system,
		SuspendSystem:    services.Suspend,
		WorkloadID:       workloadID,
	}
}
