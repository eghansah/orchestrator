package control

import (
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// An app owns the workload and ingress rule that carry its object ID. Nothing
// else changes or removes them until the app is removed or detached.

// workloadOwner returns the app owning wl, or "".
func workloadOwner(state internraft.ClusterState, wl types.Workload) string {
	parent := wl
	if wl.GroupName != "" { // a replica
		p, ok := state.Workloads[types.AppObjectID(wl.GroupName)]
		if !ok || p.Kind != wl.Kind || !strings.HasPrefix(wl.ID, p.ID+"-r") {
			return ""
		}
		parent = p
	}
	name := parent.Name()
	if app, ok := state.Apps[name]; ok && !app.Detached && parent.ID == types.AppObjectID(name) {
		return name
	}
	return ""
}

func ingressOwner(state internraft.ClusterState, ruleID string) string {
	name, ok := strings.CutPrefix(ruleID, types.AppObjectID(""))
	if app, known := state.Apps[name]; ok && known && !app.Detached {
		return name
	}
	return ""
}

func ownedError(what, app string) error {
	return status.Errorf(codes.FailedPrecondition,
		"%s belongs to app %q: change it by deploying, or run \"ctl app rm %s\" or \"ctl app detach %s\" first",
		what, app, app, app)
}

// coversDomain reports whether rule takes every request for host.
func coversDomain(rule types.IngressRule, domain types.Domain) bool {
	return (rule.DomainID == domain.ID || strings.EqualFold(rule.Host, domain.Name)) &&
		(rule.PathPrefix == "" || rule.PathPrefix == "/")
}

// CheckIngressChange returns why rule may not be written by hand: it is an
// app's, or it would take over the address an app is served on.
func (s *Server) CheckIngressChange(rule types.IngressRule) error {
	state := s.peer.State()
	if app := ingressOwner(state, rule.ID); app != "" {
		return ownedError("this ingress rule", app)
	}
	if rule.PathPrefix != "" && rule.PathPrefix != "/" {
		return nil
	}
	for _, other := range state.IngressRules {
		app := ingressOwner(state, other.ID)
		if app != "" && (rule.DomainID == other.DomainID && rule.DomainID != "" || rule.Host != "" && strings.EqualFold(rule.Host, other.Host)) {
			return ownedError(fmt.Sprintf("the address %s", other.Host), app)
		}
	}
	return nil
}

// CheckDomainInUse returns why a domain may not be removed, renamed or
// disabled.
func (s *Server) CheckDomainInUse(domainID string) error {
	state := s.peer.State()
	for _, rule := range state.IngressRules {
		if app := ingressOwner(state, rule.ID); app != "" && rule.DomainID == domainID {
			return ownedError("this domain's ingress rule", app)
		}
	}
	return nil
}

// CheckNameNotOwned returns why the workload called name may not be replaced
// by hand.
func (s *Server) CheckNameNotOwned(name string) error {
	state := s.peer.State()
	if wl, ok := state.Workloads[types.AppObjectID(name)]; ok && workloadOwner(state, wl) != "" {
		return ownedError("the workload "+name, name)
	}
	return nil
}

// appDomain finds the domain an app asks to be served on, and checks that the
// app may take it.
func appDomain(state internraft.ClusterState, app, name string) (types.Domain, error) {
	for _, d := range state.Domains {
		if !strings.EqualFold(d.Name, name) {
			continue
		}
		if !d.Enabled {
			return d, fmt.Errorf("domain %q is disabled", name)
		}
		for _, rule := range state.IngressRules {
			if rule.ID != types.AppObjectID(app) && coversDomain(rule, d) {
				return d, fmt.Errorf("domain %q is already served by ingress rule %s (to %s)", name, rule.ID, rule.ContainerFQDN)
			}
		}
		return d, nil
	}
	return types.Domain{}, fmt.Errorf("there is no domain %q: add it, with its certificate, under Domains before deploying", name)
}
