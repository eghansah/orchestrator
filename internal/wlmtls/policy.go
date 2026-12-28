package wlmtls

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// Settings returns the cluster's settings with defaults filled in.
func Settings(state internraft.ClusterState) types.MTLSSettings {
	var s types.MTLSSettings
	if state.MTLS != nil {
		s = *state.MTLS
	}
	return s.Normalized()
}

// Identity is the service identity of a workload: replicas share their
// group's.
func Identity(wl types.Workload) string {
	if wl.GroupName != "" {
		return wl.GroupName
	}
	return wl.Name()
}

// Policy is a service's policy as it takes effect under s.
type Policy struct {
	types.MTLSPolicy
	OptedOut bool // InboundOptOut, unless the cluster prohibits it
}

// PolicyFor returns identity's effective policy.
func PolicyFor(state internraft.ClusterState, identity string) Policy {
	p := state.MTLSPolicies[identity]
	p.Service = identity
	return Policy{MTLSPolicy: p, OptedOut: p.InboundOptOut && !Settings(state).ProhibitOptOut}
}

// AllowedCallers lists who may call identity: certificate names, or
// AnyWorkload. The ingress is never included unless named.
func AllowedCallers(state internraft.ClusterState, identity string) []string {
	p := PolicyFor(state, identity)
	if !p.RestrictCallers {
		if Settings(state).DefaultCallers == types.MTLSCallersNone {
			return nil
		}
		return []string{AnyWorkload}
	}
	out := make([]string, 0, len(p.AllowedCallers))
	for _, c := range p.AllowedCallers {
		if c == "ingress" {
			c = types.IdentityIngress
		}
		out = append(out, c)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AnyWorkload in a caller list admits every workload identity.
const AnyWorkload = "*"

// Unsupported says why wl cannot be protected transparently, or "". The
// answer depends only on the spec, so the leader and every node agree.
// sensitive are host paths a protected application must not be able to read
// or change; a node passes its own.
func Unsupported(wl types.Workload, sensitive ...string) string {
	if wl.Kind == types.KindStack || wl.Container == nil {
		return "Compose stacks are not supported by workload mTLS yet"
	}
	for _, p := range wl.Container.Ports {
		if strings.EqualFold(p.Protocol, "udp") {
			return fmt.Sprintf("port %d is UDP, which the proxy cannot carry", p.ContainerPort)
		}
	}
	for _, v := range wl.Container.Volumes {
		if v.EffectiveType() != types.VolumeTypeBind || !filepath.IsAbs(v.Source) {
			continue
		}
		src := filepath.Clean(v.Source)
		if src == "/" || strings.HasSuffix(src, ".sock") {
			return fmt.Sprintf("it mounts %s, which gives it control of the node", src)
		}
		for _, s := range sensitive {
			if s != "" && (within(src, s) || within(s, src)) {
				return fmt.Sprintf("it mounts %s, which overlaps %s where proxy keys or runtime state live", src, s)
			}
		}
	}
	return ""
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Proxied reports whether wl gets a proxy under the current mode.
func Proxied(state internraft.ClusterState, wl types.Workload) bool {
	return Settings(state).Mode != types.MTLSOff && Unsupported(wl) == ""
}

// TargetName is the workload name a container FQDN refers to.
func TargetName(fqdn string) string {
	return fqdn[strings.LastIndex(fqdn, ".")+1:]
}

// Ports are the TCP ports other workloads can reach identity on: declared
// ports and every port a service, ingress rule or alias refers to.
func Ports(state internraft.ClusterState, identity string) []uint32 {
	ports := map[uint32]bool{}
	names := map[string]bool{identity: true}
	for _, wl := range state.Workloads {
		if Identity(wl) != identity {
			continue
		}
		names[wl.Name()] = true
		if wl.Container != nil {
			for _, p := range wl.Container.Ports {
				if !strings.EqualFold(p.Protocol, "udp") {
					ports[p.ContainerPort] = true
				}
			}
		}
		for _, p := range wl.PortAllocations {
			if !strings.EqualFold(p.Protocol, "udp") {
				ports[p.ContainerPort] = true
			}
		}
	}
	for _, s := range state.Services {
		if names[TargetName(s.ContainerFQDN)] {
			ports[s.ContainerPort] = true
		}
	}
	for _, r := range state.IngressRules {
		if names[TargetName(r.ContainerFQDN)] {
			ports[r.ContainerPort] = true
		}
	}
	for _, h := range state.HeadlessServices {
		if names[h.Target.WorkloadName] {
			ports[h.ContainerPort] = true
		}
	}
	delete(ports, 0)
	return slices.Sorted(maps.Keys(ports))
}

// Enforcement values.
const (
	Enforced    = "enforced"
	NotEnforced = "not-enforced"
	Permissive  = "permissive"
	OptedOut    = "opted-out"
	Unprotected = "unsupported"
)

// Reasons reported while the cluster's mode is off; ctl waits for ModeOff.
const (
	ModeOff        = "cluster mTLS mode is off"
	ModeOffPending = "cluster mTLS mode is off; still behind its proxy until replaced"
)

// Enforcement says what is actually true of one replica, given what its node
// reported. r is nil when the node reported nothing, which includes nodes
// running a build without workload mTLS. It never says Enforced on the
// strength of configuration alone.
func Enforcement(state internraft.ClusterState, wl types.Workload, r *types.ReplicaMTLS) (status, reason string) {
	s := Settings(state)
	if why := Unsupported(wl); why != "" {
		return Unprotected, why
	}
	switch {
	case s.Mode == types.MTLSOff:
		if r != nil {
			return NotEnforced, ModeOffPending
		}
		return NotEnforced, ModeOff
	case r == nil:
		return NotEnforced, "no proxy reported by the node (not running, not yet migrated, or a node without this feature)"
	case r.Error != "":
		return NotEnforced, r.Error
	case !r.ProxyRunning:
		return NotEnforced, "the proxy is not running; the application is unreachable"
	case !r.Isolated:
		return NotEnforced, "the application is not running, or is reachable without going through its proxy"
	case PolicyFor(state, Identity(wl)).OptedOut:
		return OptedOut, "inbound plaintext is accepted by policy"
	case s.Mode == types.MTLSPermissive:
		return Permissive, "inbound plaintext is still accepted"
	case !r.RequiresTLS:
		return NotEnforced, "the proxy has not yet applied strict mode"
	case r.Applied != r.Wanted:
		return NotEnforced, "the proxy has not yet applied the latest configuration"
	}
	return Enforced, ""
}
