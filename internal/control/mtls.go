package control

import (
	"context"
	"fmt"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/internal/apitoken"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Workload mTLS. Every write here is admin-only: the gRPC interceptor admits
// read-only tokens to GetMTLS alone, and the web API admits administrators.

type actorKey struct{}

// WithActor names who is making a change, for the mTLS audit trail.
func WithActor(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, actorKey{}, name)
}

func (s *Server) actor(ctx context.Context) string {
	if name, ok := ctx.Value(actorKey{}).(string); ok && name != "" {
		return name
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("authorization"); len(v) > 0 {
		st := s.peer.State()
		if t, ok := apitoken.Verify(st.APITokens, st.Users, strings.TrimPrefix(v[0], "Bearer "), time.Now()); ok {
			return fmt.Sprintf("API token %q (owner %s)", t.Name, t.Owner)
		}
		return "shared admin token"
	}
	return "unknown"
}

func (s *Server) audit(ctx context.Context, service, detail string) types.MTLSAuditEntry {
	e := types.MTLSAuditEntry{At: time.Now(), Actor: s.actor(ctx), Service: service, Detail: detail}
	slog.Info("mtls policy change", "actor", e.Actor, "service", service, "change", detail)
	return e
}

// SetMTLSSettings changes the cluster-wide controls.
func (s *Server) SetMTLSSettings(ctx context.Context, req *gen.SetMTLSSettingsRequest) (*gen.MTLSReport, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	next := wlmtls.Settings(state)
	prev := next
	var changes []string
	if req.Mode != nil {
		next.Mode = types.MTLSMode(req.GetMode())
		changes = append(changes, "mode="+req.GetMode())
	}
	if req.ProhibitOptOut != nil {
		next.ProhibitOptOut = req.GetProhibitOptOut()
		changes = append(changes, fmt.Sprintf("prohibit_opt_out=%t", next.ProhibitOptOut))
	}
	if req.DefaultCallers != nil {
		next.DefaultCallers = req.GetDefaultCallers()
		changes = append(changes, "default_callers="+next.DefaultCallers)
	}
	if req.CertTtlSeconds != nil {
		next.CertTTL = time.Duration(req.GetCertTtlSeconds()) * time.Second
		changes = append(changes, "cert_ttl="+next.CertTTL.String())
		if req.RenewBeforeSeconds == nil && next.RenewBefore >= next.CertTTL {
			next.RenewBefore = next.CertTTL / 3
		}
	}
	if req.RenewBeforeSeconds != nil {
		next.RenewBefore = time.Duration(req.GetRenewBeforeSeconds()) * time.Second
		changes = append(changes, "renew_before="+next.RenewBefore.String())
	}
	if len(changes) == 0 {
		return nil, status.Error(codes.InvalidArgument, "nothing to change")
	}
	next = next.Normalized()
	if err := next.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// Turning prohibition on, or reaching strict under it, must not strand
	// anything: whatever could not be protected is named first.
	if next.ProhibitOptOut && next.Mode == types.MTLSStrict && (!prev.ProhibitOptOut || prev.Mode != types.MTLSStrict) {
		var blocked []string
		for _, wl := range state.Workloads {
			if why := wlmtls.Unsupported(wl); why != "" && wl.Phase != types.PhaseRemoving {
				blocked = append(blocked, fmt.Sprintf("%s (%s)", wl.Name(), why))
			}
		}
		if len(blocked) > 0 {
			slices.Sort(blocked)
			return nil, status.Errorf(codes.FailedPrecondition,
				"opt-outs cannot be prohibited while these workloads cannot be protected: %s", strings.Join(blocked, "; "))
		}
	}
	if next.Mode == types.MTLSStrict && prev.Mode != types.MTLSStrict {
		if waiting := s.notReadyForStrict(state, prev.Mode); len(waiting) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"callers would fail against replicas without a proxy; set mode permissive and wait for it first. Waiting on: %s", strings.Join(waiting, ", "))
		}
	}
	if next.Mode != types.MTLSOff && len(next.CAs) == 0 {
		ca, err := wlmtls.NewCA(time.Now())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "create workload CA: %v", err)
		}
		ca.Signing = true
		next.CAs = []types.WorkloadCA{ca}
	}
	if err := s.peer.SetMTLSSettings(next, s.audit(ctx, "", strings.Join(changes, " "))); err != nil {
		return nil, raftStatus(err, "set mTLS settings: %v", err)
	}
	s.kickReconciler()
	return s.mtlsReport(""), nil
}

// notReadyForStrict names the running replicas that could be protected and are
// not yet. Strict callers dial every one of them with TLS.
func (s *Server) notReadyForStrict(state internraft.ClusterState, from types.MTLSMode) []string {
	actual := s.allStates()
	var out []string
	for _, wl := range state.Workloads {
		if wl.Phase != types.PhaseRunning || isReplicaParent(wl) || wlmtls.Unsupported(wl) != "" || wl.Kind != types.KindContainer {
			continue
		}
		ready := from == types.MTLSPermissive && slices.ContainsFunc(actual[wl.NodeID].Containers, func(c types.ActualContainer) bool {
			return c.WorkloadID == wl.ID && c.MTLS != nil && c.MTLS.ProxyRunning
		})
		if !ready {
			out = append(out, wl.Name())
		}
	}
	slices.Sort(out)
	return out
}

// RotateMTLSCA adds a trusted CA, makes one the signing CA, or retires one.
func (s *Server) RotateMTLSCA(ctx context.Context, req *gen.RotateMTLSCARequest) (*gen.MTLSReport, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	next := wlmtls.Settings(s.peer.State())
	next.CAs = slices.Clone(next.CAs)
	index := slices.IndexFunc(next.CAs, func(c types.WorkloadCA) bool { return c.ID == req.CaId })
	detail := "ca " + req.Action
	switch req.Action {
	case "add":
		ca, err := wlmtls.NewCA(time.Now())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "create workload CA: %v", err)
		}
		ca.Signing = len(next.CAs) == 0
		next.CAs = append(next.CAs, ca)
		detail += " " + ca.ID
	case "activate":
		if index < 0 {
			return nil, status.Errorf(codes.NotFound, "no CA %q", req.CaId)
		}
		for i := range next.CAs {
			next.CAs[i].Signing = i == index
		}
		detail += " " + req.CaId
	case "retire":
		if index < 0 {
			return nil, status.Errorf(codes.NotFound, "no CA %q", req.CaId)
		}
		if next.CAs[index].Signing {
			return nil, status.Error(codes.FailedPrecondition, "the signing CA cannot be retired; activate another first")
		}
		next.CAs = slices.Delete(next.CAs, index, index+1)
		detail += " " + req.CaId
	default:
		return nil, status.Error(codes.InvalidArgument, "action must be add, activate or retire")
	}
	if err := s.peer.SetMTLSSettings(next, s.audit(ctx, "", detail)); err != nil {
		return nil, raftStatus(err, "rotate CA: %v", err)
	}
	return s.mtlsReport(""), nil
}

// SetMTLSPolicy changes one service's opt-out, caller list or PROXY protocol.
func (s *Server) SetMTLSPolicy(ctx context.Context, req *gen.SetMTLSPolicyRequest) (*gen.MTLSReport, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	identities := map[string]bool{}
	for _, wl := range state.Workloads {
		identities[wlmtls.Identity(wl)] = true
	}
	policy, existed := state.MTLSPolicies[req.Service]
	if !identities[req.Service] && !existed {
		return nil, status.Errorf(codes.NotFound, "no service %q (use the workload or replica group name)", req.Service)
	}
	policy.Service = req.Service
	var changes []string
	if req.InboundOptOut != nil {
		policy.InboundOptOut = req.GetInboundOptOut()
		if policy.InboundOptOut && wlmtls.Settings(state).ProhibitOptOut {
			return nil, status.Error(codes.FailedPrecondition, "this cluster prohibits opting out of mTLS")
		}
		changes = append(changes, fmt.Sprintf("inbound_opt_out=%t", policy.InboundOptOut))
	}
	if req.ProxyProtocol != nil {
		policy.ProxyProtocol = req.GetProxyProtocol()
		changes = append(changes, fmt.Sprintf("proxy_protocol=%t", policy.ProxyProtocol))
	}
	if req.RestrictCallers != nil {
		policy.RestrictCallers = req.GetRestrictCallers()
		policy.AllowedCallers = nil
		if policy.RestrictCallers {
			for _, c := range req.AllowedCallers {
				if c != wlmtls.AnyWorkload && c != "ingress" && !identities[c] {
					return nil, status.Errorf(codes.InvalidArgument,
						"unknown caller %q; use a workload name, \"ingress\" or %q for any workload", c, wlmtls.AnyWorkload)
				}
			}
			policy.AllowedCallers = slices.Sorted(slices.Values(req.AllowedCallers))
			changes = append(changes, "allowed_callers="+strings.Join(policy.AllowedCallers, ","))
		} else {
			changes = append(changes, "allowed_callers=cluster default")
		}
	}
	if len(changes) == 0 {
		return nil, status.Error(codes.InvalidArgument, "nothing to change")
	}
	entry := s.audit(ctx, req.Service, strings.Join(changes, " "))
	policy.UpdatedBy, policy.UpdatedAt = entry.Actor, entry.At
	if err := s.peer.SetMTLSPolicy(policy, entry); err != nil {
		return nil, raftStatus(err, "set mTLS policy: %v", err)
	}
	return s.mtlsReport(req.Service), nil
}

// GetMTLS reports configured policy and, separately, what is enforced.
func (s *Server) GetMTLS(_ context.Context, req *gen.GetMTLSRequest) (*gen.MTLSReport, error) {
	return s.mtlsReport(req.GetService()), nil
}

// MTLSReportFor is GetMTLS for callers in this process.
func (s *Server) MTLSReportFor(service string) *gen.MTLSReport { return s.mtlsReport(service) }

func (s *Server) mtlsReport(only string) *gen.MTLSReport {
	state := s.peer.State()
	settings := wlmtls.Settings(state)
	actual := s.allStates()
	out := &gen.MTLSReport{
		Mode: string(settings.Mode), ProhibitOptOut: settings.ProhibitOptOut, DefaultCallers: settings.DefaultCallers,
		CertTtlSeconds: int64(settings.CertTTL.Seconds()), RenewBeforeSeconds: int64(settings.RenewBefore.Seconds()),
	}
	// Private keys are never copied into a report.
	for _, ca := range settings.CAs {
		info := &gen.MTLSCAInfo{Id: ca.ID, Signing: ca.Signing, CreatedAt: ca.CreatedAt.Unix()}
		if _, cert, err := wlmtls.Inspect([]byte(ca.CertPEM)); err == nil {
			info.NotAfter = cert.NotAfter.Unix()
		}
		out.Cas = append(out.Cas, info)
	}

	members := map[string][]types.Workload{}
	for _, wl := range state.Workloads {
		if isReplicaParent(wl) || wl.Phase == types.PhaseRemoving {
			continue
		}
		members[wlmtls.Identity(wl)] = append(members[wlmtls.Identity(wl)], wl)
	}
	for _, id := range slices.Sorted(maps.Keys(members)) {
		if only != "" && id != only {
			continue
		}
		p := wlmtls.PolicyFor(state, id)
		svc := &gen.MTLSServiceInfo{
			Service: id, InboundOptOut: p.InboundOptOut, OptOutEffective: p.OptedOut,
			RestrictCallers: p.RestrictCallers, AllowedCallers: wlmtls.AllowedCallers(state, id),
			ProxyProtocol: p.ProxyProtocol, UpdatedBy: p.UpdatedBy, Ports: wlmtls.Ports(state, id),
		}
		if !p.UpdatedAt.IsZero() {
			svc.UpdatedAt = p.UpdatedAt.Unix()
		}
		slices.SortFunc(members[id], func(a, b types.Workload) int { return strings.Compare(a.ID, b.ID) })
		for _, wl := range members[id] {
			r := &gen.MTLSReplicaInfo{WorkloadId: wl.ID, Name: wl.Name(), NodeId: wl.NodeID}
			var observed *types.ReplicaMTLS
			ns := actual[wl.NodeID]
			if time.Since(ns.ReportedAt) < 90*time.Second {
				for _, c := range ns.Containers {
					if c.WorkloadID == wl.ID {
						observed = c.MTLS
					}
				}
			}
			r.Enforcement, r.Reason = wlmtls.Enforcement(state, wl, observed)
			if observed != nil {
				r.CertSerial, r.RenewalError = observed.CertSerial, observed.RenewalError
				if !observed.CertNotAfter.IsZero() {
					r.CertNotAfter = observed.CertNotAfter.Unix()
				}
			}
			svc.Replicas = append(svc.Replicas, r)
		}
		out.Services = append(out.Services, svc)
	}
	for _, e := range slices.Backward(state.MTLSAudit) {
		if (only == "" || e.Service == only || e.Service == "") && len(out.Audit) < 100 {
			out.Audit = append(out.Audit, &gen.MTLSAuditRecord{At: e.At.Unix(), Actor: e.Actor, Service: e.Service, Detail: e.Detail})
		}
	}
	return out
}

// SignWorkloadCert issues a certificate to the node holding callerCert. The
// identity comes from cluster state, never from the request: a replica's from
// the workload assigned to that node.
func (s *Server) SignWorkloadCert(callerCert []byte, req *gen.SignWorkloadCertRequest) (*gen.SignWorkloadCertResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	state := s.peer.State()
	nodeID := ""
	for id, n := range state.Nodes {
		if len(n.TLSCert) > 0 && string(n.TLSCert) == string(callerCert) {
			nodeID = id
		}
	}
	if nodeID == "" {
		return nil, status.Error(codes.PermissionDenied, "the caller is not a registered node")
	}
	settings := wlmtls.Settings(state)
	ca, ok := settings.SigningCA()
	if !ok || settings.Mode == types.MTLSOff {
		return nil, status.Error(codes.FailedPrecondition, "workload mTLS is off")
	}
	var identity, replica string
	switch {
	case req.WorkloadId != "":
		wl, ok := state.Workloads[req.WorkloadId]
		if !ok || wl.NodeID != nodeID || wl.Phase == types.PhaseRemoving || isReplicaParent(wl) {
			return nil, status.Errorf(codes.PermissionDenied, "workload %s is not assigned to node %s", req.WorkloadId, nodeID)
		}
		if why := wlmtls.Unsupported(wl); why != "" {
			return nil, status.Error(codes.FailedPrecondition, why)
		}
		identity, replica = wlmtls.Identity(wl), wl.ID
	case req.System == types.IdentityIngress || req.System == types.IdentityHealth:
		identity, replica = req.System, nodeID
	default:
		return nil, status.Error(codes.InvalidArgument, "no workload or system identity named")
	}
	cert, err := wlmtls.Sign(ca, req.CsrPem, identity, replica, settings.CertTTL, time.Now())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "sign: %v", err)
	}
	slog.Info("workload certificate issued", "identity", identity, "replica", replica, "node", nodeID)
	return &gen.SignWorkloadCertResponse{CertPem: cert}, nil
}
