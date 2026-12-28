package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/eghansah/orchestrator/internal/agent"
	"github.com/eghansah/orchestrator/internal/control"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/localregistry"
	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/observed"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

func newMTLSManager(cfg config, peer *internraft.Peer, nc *nerdctl.Client, observations *observed.Store, ctrl *control.Server, cert tls.Certificate) (*agent.MTLSManager, error) {
	pool, err := netip.ParsePrefix(cfg.mtlsCIDR)
	if err != nil || !pool.Addr().Is4() || pool.Bits() > 22 {
		return nil, fmt.Errorf("--mtls-cidr %q: need an IPv4 range of /22 or larger", cfg.mtlsCIDR)
	}
	if conflicts := hostConflicts(pool.Masked()); len(conflicts) > 0 {
		slog.Warn("--mtls-cidr overlaps networks on this host; protected workloads cannot reach them: " +
			meshcidr.Describe(pool.Masked(), conflicts))
	}
	dataDir, err := filepath.Abs(cfg.dataDir)
	if err != nil {
		return nil, err
	}
	sensitive := []string{dataDir, xdgRuntimeDir()}
	if home, err := os.UserHomeDir(); err == nil {
		for _, dir := range []string{".local/share/containerd", ".local/share/nerdctl", ".config/cni", ".config/containerd"} {
			sensitive = append(sensitive, filepath.Join(home, dir))
		}
	}
	// What is sent to the leader is only a request; the leader takes the
	// identity from cluster state and this node's certificate.
	sign := func(ctx context.Context, req *gen.SignWorkloadCertRequest) (string, error) {
		if peer.IsLeader() {
			resp, err := ctrl.SignWorkloadCert(tlsutil.CertDER(cert), req)
			return resp.GetCertPem(), err
		}
		leader, ok := peer.State().Nodes[peer.LeaderID()]
		if !ok {
			return "", errors.New("there is no leader to sign certificates")
		}
		conn, err := grpc.NewClient(leader.Address, grpc.WithTransportCredentials(credentials.NewTLS(tlsutil.ClientTLSConfig(cert, leader.TLSCert))))
		if err != nil {
			return "", err
		}
		defer conn.Close()
		resp, err := gen.NewNodeServiceClient(conn).SignWorkloadCert(ctx, req)
		return resp.GetCertPem(), err
	}
	return agent.NewMTLSManager(nc, agent.MTLSOptions{
		NodeID: cfg.nodeID, DataDir: dataDir, Pool: pool.Masked(),
		Image: localregistry.PinnedRef(cfg.registryAddr, cfg.mtlsImageTag, cfg.mtlsImageDigest),
		State: peer.State, Actual: observations.AllStates, Sign: sign,
		MeshNet: nc.MeshNetwork, Sensitive: sensitive,
	}), nil
}

// defaultStrictMTLS turns workload mTLS on for a cluster that has no nodes
// yet and no setting of its own.
func defaultStrictMTLS(peer *internraft.Peer) error {
	state := peer.State()
	if state.MTLS != nil || len(state.Nodes) > 0 {
		return nil
	}
	ca, err := wlmtls.NewCA(time.Now())
	if err != nil {
		return err
	}
	ca.Signing = true
	s := types.MTLSSettings{Mode: types.MTLSStrict, CAs: []types.WorkloadCA{ca}}.Normalized()
	return peer.SetMTLSSettings(s, types.MTLSAuditEntry{At: time.Now(), Actor: "new cluster default", Detail: "mode=strict"})
}

func (ns *nodeServer) SignWorkloadCert(ctx context.Context, req *gen.SignWorkloadCertRequest) (*gen.SignWorkloadCertResponse, error) {
	if ns.ctrl == nil {
		return nil, errors.New("not ready")
	}
	return ns.ctrl.SignWorkloadCert(tlsutil.PeerCertDER(ctx), req)
}
