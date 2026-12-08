// Package meshidx aggregates container mesh IPs (mesh0 / WireGuard overlay
// addresses) into the names served under the "mesh." DNS zone, so that
// managed containers (and ingressd) can dial each other directly over the
// mesh. See docs/mesh-network.md for the naming contract:
//
//	web.mesh           standalone singleton, or every instance of replica group web
//	web-0.mesh         standalone replica instance web-0
//	api.shop.mesh      every instance of Compose service api in stack shop
//	                   (across all replicas shop-0, shop-1, ... when replicated)
//	api-1.shop.mesh    Compose ordinal 1 of api in a non-replicated stack shop
//	api.shop-0.mesh    instances of api in stack replica shop-0
//	api-1.shop-0.mesh  ordinal 1 of api in stack replica shop-0
package meshidx

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// MaxStateAge bounds how long a lost node or failed runtime poll can leave
// unreachable addresses in DNS. Transient poll failures retain the last snapshot.
const MaxStateAge = 2 * time.Minute

// Zone is the DNS zone mesh names are served under.
const Zone = "mesh"

// MeshEntry maps a mesh DNS name (lowercase, without the zone suffix) to the
// mesh IPs of the live container instances it identifies across all nodes.
type MeshEntry struct {
	Name    string   `json:"name"`     // e.g. "web", "web-0", "api.shop"
	MeshIPs []string `json:"mesh_ips"` // one IP per live container instance
}

// Index is the result of Build: the publishable records plus actionable
// diagnostics for records that were suppressed rather than guessed at.
type Index struct {
	Entries  []MeshEntry
	Problems []string
}

// BuildMeshEntries returns Build(...).Entries for callers that only need records.
func BuildMeshEntries(allStates map[string]types.ActualWorkloadState, raftState internraft.ClusterState) []MeshEntry {
	return Build(allStates, raftState, time.Now()).Entries
}

type record struct {
	owner    string
	ips      []string
	conflict []string // other owners claiming the same name
}

// Instance is one eligible, identity-checked container instance: running,
// with a valid mesh IP in its node's subnet, on a healthy or draining node
// with a fresh report, and resolving to the Raft workload placed there.
type Instance struct {
	NodeID    string
	Workload  types.Workload // the leaf workload (a replica child for replica groups)
	Container types.ActualContainer
	IP        string
	names     []ownedName
}

// EligibleInstances returns every publishable instance, deduplicated by node
// and container ID, in deterministic order. Containers is the canonical
// inspected snapshot; stack services are a presentation view of the same
// instances.
func EligibleInstances(allStates map[string]types.ActualWorkloadState, raftState internraft.ClusterState, now time.Time) []Instance {
	var out []Instance
	seen := map[string]bool{}
	for nodeID, nodeState := range allStates {
		node, exists := raftState.Nodes[nodeID]
		if !exists || (node.Status != types.NodeHealthy && node.Status != types.NodeDraining) ||
			nodeState.ReportedAt.IsZero() || now.Sub(nodeState.ReportedAt) > MaxStateAge {
			continue
		}
		subnet, err := netip.ParsePrefix(node.MeshSubnet)
		if err != nil {
			continue
		}
		candidates := slices.Clone(nodeState.Containers)
		for _, st := range nodeState.Stacks {
			candidates = append(candidates, st.Services...)
		}
		for _, c := range candidates {
			id := c.ContainerID
			if id == "" {
				id = c.Name
			}
			if seen[nodeID+"/"+id] {
				continue
			}
			ip, ok := eligibleIP(c, subnet)
			if !ok {
				continue
			}
			wl, ok := raftState.Workloads[c.WorkloadID]
			if !ok || wl.NodeID != nodeID || wl.Phase == types.PhaseRemoving {
				continue
			}
			names := instanceNames(wl, c)
			if len(names) == 0 {
				continue
			}
			seen[nodeID+"/"+id] = true
			out = append(out, Instance{NodeID: nodeID, Workload: wl, Container: c, IP: ip, names: names})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		return out[i].NodeID+out[i].Container.ContainerID < out[j].NodeID+out[j].Container.ContainerID
	})
	return out
}

// Build derives the mesh DNS records from every node's actual state: the
// automatic workload, replica and Compose names for every eligible instance
// (see EligibleInstances), plus every headless service alias. An alias whose
// target has no eligible instance is still published, with no addresses, so
// it answers NOERROR rather than NXDOMAIN. A name claimed by two logical
// owners, or that is not a valid DNS name, is suppressed and reported.
func Build(allStates map[string]types.ActualWorkloadState, raftState internraft.ClusterState, now time.Time) Index {
	records := map[string]*record{}
	problems := map[string]bool{}
	add := func(name, owner string, ips ...string) {
		key := strings.ToLower(name)
		if err := ValidateName(key); err != nil {
			problems[fmt.Sprintf("mesh name %q (%s) suppressed: %v", name, owner, err)] = true
			return
		}
		r := records[key]
		if r == nil {
			r = &record{owner: owner}
			records[key] = r
		}
		if r.owner != owner && !slices.Contains(r.conflict, owner) {
			r.conflict = append(r.conflict, owner)
		}
		r.ips = append(r.ips, ips...)
	}

	instances := EligibleInstances(allStates, raftState, now)
	for _, inst := range instances {
		for _, n := range inst.names {
			add(n.name, n.owner, inst.IP)
		}
	}
	for _, hs := range raftState.HeadlessServices {
		var ips []string
		for _, inst := range ResolveTarget(raftState, hs.Target, instances) {
			ips = append(ips, inst.IP)
		}
		add(hs.Name, "headless service "+hs.ID, ips...)
	}

	entries := make([]MeshEntry, 0, len(records))
	for name, r := range records {
		if len(r.conflict) > 0 {
			owners := append([]string{r.owner}, r.conflict...)
			sort.Strings(owners)
			problems[fmt.Sprintf("mesh name %q is claimed by %s; record suppressed — rename one workload or service to restore it",
				name, strings.Join(owners, " and "))] = true
			continue
		}
		sort.Strings(r.ips)
		entries = append(entries, MeshEntry{Name: name, MeshIPs: slices.Compact(r.ips)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	idx := Index{Entries: entries}
	for p := range problems {
		idx.Problems = append(idx.Problems, p)
	}
	sort.Strings(idx.Problems)
	return idx
}

// TargetWorkload finds the top-level workload a headless target is bound to:
// by kind and name, or by ID for a legacy target. ok=false comes with the
// reason the target is unbound.
func TargetWorkload(state internraft.ClusterState, t types.HeadlessTarget) (wl types.Workload, reason string, ok bool) {
	if t.WorkloadName == "" {
		wl, ok = state.Workloads[t.WorkloadID]
		if !ok || wl.GroupName != "" {
			return wl, "target workload was removed", false
		}
		return wl, "", true
	}
	var matches []types.Workload
	for _, w := range state.Workloads {
		if w.GroupName == "" && w.Kind == t.WorkloadKind && w.Name() == t.WorkloadName {
			matches = append(matches, w)
		}
	}
	kind := "container"
	if t.WorkloadKind == types.KindStack {
		kind = "stack"
	}
	switch len(matches) {
	case 0:
		return wl, fmt.Sprintf("no %s workload named %q is deployed", kind, t.WorkloadName), false
	case 1:
		return matches[0], "", true
	}
	return wl, fmt.Sprintf("%d %s workloads are named %q; remove the duplicates", len(matches), kind, t.WorkloadName), false
}

// BindByName converts an ID-bound target (from an alias saved before name
// binding, or a client that sends only workload_id) into a kind+name binding
// while its workload exists. Name-bound targets drop any stale ID. Both the
// save and preview paths apply it, so they accept the same input.
func BindByName(state internraft.ClusterState, t types.HeadlessTarget) types.HeadlessTarget {
	if t.WorkloadName != "" {
		t.WorkloadID = ""
		return t
	}
	if wl, ok := state.Workloads[t.WorkloadID]; ok && wl.GroupName == "" {
		t.WorkloadKind, t.WorkloadName, t.WorkloadID = wl.Kind, wl.Name(), ""
	}
	return t
}

// ResolveTarget returns the instances a headless target currently selects.
// Group membership comes from the bound workload's own replica child IDs,
// so a pinned replica never expands to its group or to another replica. A
// target whose workload, replica or service is gone selects nothing; once a
// workload of that kind and name is redeployed, the target selects it again.
func ResolveTarget(state internraft.ClusterState, t types.HeadlessTarget, instances []Instance) []Instance {
	wl, _, ok := TargetWorkload(state, t)
	if !ok {
		return nil
	}
	members := map[string]bool{}
	if n := wl.ReplicaCount(); n > 1 {
		switch {
		case t.Selection == types.HeadlessGroup:
			for i := range n {
				members[types.ReplicaChildID(wl.ID, i)] = true
			}
		case t.ReplicaIndex >= 0 && t.ReplicaIndex < n:
			members[types.ReplicaChildID(wl.ID, t.ReplicaIndex)] = true
		}
	} else {
		members[wl.ID] = true
	}
	var out []Instance
	for _, inst := range instances {
		if !members[inst.Workload.ID] || inst.Workload.Kind != wl.Kind {
			continue
		}
		if wl.Kind == types.KindStack {
			if inst.Container.ComposeService != t.ComposeService {
				continue
			}
			if t.Selection == types.HeadlessReplica && inst.Container.ComposeNumber != t.Ordinal {
				continue
			}
		}
		out = append(out, inst)
	}
	return out
}

// ValidateHeadless checks a headless service against current desired state:
// a single-label DNS name that collides with no other alias and no automatic
// standalone workload or replica instance name, and a target that references
// an existing top-level workload with a complete selection. The target may
// currently have no running instance.
func ValidateHeadless(state internraft.ClusterState, hs types.HeadlessService) error {
	name := strings.ToLower(hs.Name)
	if !dnsLabel.MatchString(name) {
		return fmt.Errorf("name %q must be a single DNS label: 1-63 characters of [a-z0-9-], not starting or ending with '-'", hs.Name)
	}
	if hs.ContainerPort == 0 || hs.ContainerPort > 65535 {
		return fmt.Errorf("container port must be 1-65535")
	}
	for id, other := range state.HeadlessServices {
		if id != hs.ID && strings.EqualFold(other.Name, hs.Name) {
			return fmt.Errorf("name %q is already used by headless service %s", hs.Name, other.ID)
		}
	}
	for _, wl := range state.Workloads {
		if wl.GroupName != "" || wl.Kind != types.KindContainer {
			continue
		}
		if slices.Contains(reservedNames(wl), name) {
			return fmt.Errorf("name %q collides with the mesh name of workload %s (%s)", hs.Name, wl.ID, wl.Name())
		}
	}
	t := hs.Target
	if t.WorkloadName == "" {
		return fmt.Errorf("target workload name is required")
	}
	wl, reason, ok := TargetWorkload(state, t)
	if !ok {
		return fmt.Errorf("%s", reason)
	}
	if t.Selection != types.HeadlessGroup && t.Selection != types.HeadlessReplica {
		return fmt.Errorf("selection must be %q or %q", types.HeadlessGroup, types.HeadlessReplica)
	}
	if t.Selection == types.HeadlessReplica && wl.ReplicaCount() > 1 && (t.ReplicaIndex < 0 || t.ReplicaIndex >= wl.ReplicaCount()) {
		return fmt.Errorf("replica index %d is outside 0-%d", t.ReplicaIndex, wl.ReplicaCount()-1)
	}
	switch wl.Kind {
	case types.KindContainer:
		if t.ComposeService != "" || t.Ordinal != 0 {
			return fmt.Errorf("compose service and ordinal apply only to stacks")
		}
	case types.KindStack:
		if t.ComposeService == "" {
			return fmt.Errorf("a stack target requires its compose service")
		}
		if t.Selection == types.HeadlessReplica && t.Ordinal < 1 {
			return fmt.Errorf("a specific stack target requires the service instance ordinal (1 or higher)")
		}
		if t.Selection == types.HeadlessGroup && t.Ordinal != 0 {
			return fmt.Errorf("ordinal applies only to a specific target")
		}
	}
	return nil
}

// eligibleIP returns c's mesh IP if c is running and the IP is a valid IPv4
// address inside the reporting node's assigned subnet.
func eligibleIP(c types.ActualContainer, subnet netip.Prefix) (string, bool) {
	if !strings.HasPrefix(strings.ToLower(c.Status), "up") {
		return "", false
	}
	addr, err := netip.ParseAddr(c.MeshIP)
	if err != nil || !addr.Is4() || !subnet.Contains(addr) {
		return "", false
	}
	return addr.String(), true
}

type ownedName struct{ name, owner string }

// instanceNames returns the mesh names one observed container instance of wl
// contributes to, each tagged with its logical owner. Owners distinguish, for
// example, a replica group "web" from an unrelated singleton named "web".
func instanceNames(wl types.Workload, c types.ActualContainer) []ownedName {
	switch {
	case wl.Kind == types.KindContainer && wl.Container != nil:
		// A compose container or a differently named container carrying
		// this label is not the standalone instance Raft placed.
		if c.ComposeProject != "" || c.Name != wl.Container.Name {
			return nil
		}
		if wl.GroupName == "" {
			return []ownedName{{wl.Container.Name, "workload " + wl.ID}}
		}
		return []ownedName{
			{wl.GroupName, "replica group " + wl.GroupName},
			{wl.Container.Name, "workload " + wl.ID},
		}
	case wl.Kind == types.KindStack && wl.Stack != nil:
		if c.ComposeProject != wl.Stack.Name || c.ComposeService == "" {
			return nil
		}
		svc, stack := c.ComposeService, wl.Stack.Name
		instanceOwner := fmt.Sprintf("service %s of stack workload %s", svc, wl.ID)
		var names []ownedName
		if wl.GroupName == "" {
			names = append(names, ownedName{svc + "." + stack, instanceOwner})
		} else {
			names = append(names,
				ownedName{svc + "." + wl.GroupName, fmt.Sprintf("service %s of stack replica group %s", svc, wl.GroupName)},
				ownedName{svc + "." + stack, instanceOwner})
		}
		// An ordinal alias always names the stack instance, never the
		// replica group, so it identifies exactly one container.
		if c.ComposeNumber > 0 {
			names = append(names, ownedName{fmt.Sprintf("%s-%d.%s", svc, c.ComposeNumber, stack),
				fmt.Sprintf("%s #%d", instanceOwner, c.ComposeNumber)})
		}
		return names
	}
	return nil
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateName reports whether name (without the zone suffix) is a valid
// lowercase DNS name whose fully qualified form fits the 253-octet limit.
func ValidateName(name string) error {
	if len(name)+len(Zone)+1 > 253 {
		return fmt.Errorf("name exceeds 253 characters with the .%s zone", Zone)
	}
	for label := range strings.SplitSeq(name, ".") {
		if !dnsLabel.MatchString(label) {
			return fmt.Errorf("label %q must be 1-63 characters of [a-z0-9-] and not start or end with '-'", label)
		}
	}
	return nil
}

// GroupNameForWorkload returns the replica group name for replicas and the
// workload's own name for singletons. Used by ingress/proxy config writers to
// find a standalone workload's mesh record.
func GroupNameForWorkload(wl types.Workload) string {
	if wl.GroupName != "" {
		return wl.GroupName
	}
	return wl.Name()
}

// reservedNames returns the lowercase names a top-level (non-replica-child)
// workload reserves in its kind's namespace: its own name plus one per
// replica instance.
func reservedNames(wl types.Workload) []string {
	name := strings.ToLower(wl.Name())
	if name == "" {
		return nil
	}
	names := []string{name}
	replicas := 0
	if wl.Container != nil {
		replicas = wl.Container.Replicas
	} else if wl.Stack != nil {
		replicas = wl.Stack.Replicas
	}
	if replicas > 1 {
		for i := range replicas {
			names = append(names, fmt.Sprintf("%s-%d", name, i))
		}
	}
	return names
}

// NameConflict reports whether submitting wl would make a mesh name ambiguous:
// it shares a name with another workload of the same kind or a headless
// service alias, or its replica instance names (name-0, name-1, ...) collide
// with another workload's names or an alias.
// Replica children are covered by their parent and are not checked.
func NameConflict(state internraft.ClusterState, wl types.Workload) error {
	if wl.GroupName != "" {
		return nil
	}
	mine := reservedNames(wl)
	if wl.Kind == types.KindContainer {
		for _, hs := range state.HeadlessServices {
			if slices.Contains(mine, strings.ToLower(hs.Name)) {
				return fmt.Errorf("name %q is already used by headless service %s; mesh DNS names must identify one target — choose another name",
					strings.ToLower(hs.Name), hs.ID)
			}
		}
	}
	for _, other := range state.Workloads {
		if other.ID == wl.ID || other.GroupName != "" || other.Kind != wl.Kind {
			continue
		}
		for _, n := range reservedNames(other) {
			if slices.Contains(mine, n) {
				return fmt.Errorf("name %q is already used by workload %s (%s); mesh DNS names must identify one workload — choose another name",
					n, other.ID, other.Name())
			}
		}
	}
	return nil
}

// ExplainUnavailable says why a target currently selects no instance, by
// walking the same checks as EligibleInstances over the raw reports of the
// nodes its workloads are placed on. It returns the first failing check.
func ExplainUnavailable(allStates map[string]types.ActualWorkloadState, state internraft.ClusterState, t types.HeadlessTarget, now time.Time) string {
	wl, reason, ok := TargetWorkload(state, t)
	if !ok {
		return reason
	}
	var members []string
	if n := wl.ReplicaCount(); n > 1 {
		if t.Selection == types.HeadlessGroup {
			for i := range n {
				members = append(members, types.ReplicaChildID(wl.ID, i))
			}
		} else if t.ReplicaIndex >= 0 && t.ReplicaIndex < n {
			members = append(members, types.ReplicaChildID(wl.ID, t.ReplicaIndex))
		} else {
			return fmt.Sprintf("replica %d was scaled away", t.ReplicaIndex)
		}
	} else {
		members = []string{wl.ID}
	}
	var reasons []string
	for _, id := range members {
		reasons = append(reasons, explainMember(allStates, state, t, id, now))
	}
	return strings.Join(slices.Compact(reasons), "; ")
}

func explainMember(allStates map[string]types.ActualWorkloadState, state internraft.ClusterState, t types.HeadlessTarget, id string, now time.Time) string {
	member, ok := state.Workloads[id]
	if !ok {
		return id + " has not been created yet"
	}
	name := member.Name()
	if member.NodeID == "" {
		return name + " is not scheduled on a node"
	}
	node, ok := state.Nodes[member.NodeID]
	if !ok || (node.Status != types.NodeHealthy && node.Status != types.NodeDraining) {
		return fmt.Sprintf("node %s running %s is not healthy", member.NodeID, name)
	}
	report, ok := allStates[member.NodeID]
	if !ok || report.ReportedAt.IsZero() {
		return fmt.Sprintf("no state report from node %s yet", member.NodeID)
	}
	if age := now.Sub(report.ReportedAt); age > MaxStateAge {
		return fmt.Sprintf("node %s's last state report is %s old", member.NodeID, age.Round(time.Second))
	}
	subnet, err := netip.ParsePrefix(node.MeshSubnet)
	if err != nil {
		return fmt.Sprintf("node %s has no mesh subnet assigned", member.NodeID)
	}
	var unlabeled, ordinals []string
	for _, c := range report.Containers {
		switch {
		case member.Kind == types.KindStack && member.Stack != nil:
			if c.ComposeProject != member.Stack.Name || c.ComposeService != t.ComposeService {
				continue
			}
			if c.WorkloadID == "" {
				unlabeled = append(unlabeled, c.Name)
				continue
			}
			if t.Selection == types.HeadlessReplica && c.ComposeNumber != t.Ordinal {
				ordinals = append(ordinals, strconv.Itoa(c.ComposeNumber))
				continue
			}
		case member.Container != nil:
			if c.Name != member.Container.Name || c.ComposeProject != "" {
				continue
			}
			if c.WorkloadID != member.ID {
				unlabeled = append(unlabeled, c.Name)
				continue
			}
		default:
			continue
		}
		if !strings.HasPrefix(strings.ToLower(c.Status), "up") {
			return fmt.Sprintf("container %s on %s is %q, not running", c.Name, member.NodeID, c.Status)
		}
		if c.MeshIP == "" {
			return fmt.Sprintf("container %s on %s has no mesh0 address — it was created before mesh attachment (or mesh0 is not ready on that node); redeploy it", c.Name, member.NodeID)
		}
		if addr, err := netip.ParseAddr(c.MeshIP); err != nil || !subnet.Contains(addr) {
			return fmt.Sprintf("container %s's mesh IP %s is outside node %s's subnet %s", c.Name, c.MeshIP, member.NodeID, node.MeshSubnet)
		}
		return fmt.Sprintf("container %s looks eligible; the next state report should publish it", c.Name)
	}
	switch {
	case len(unlabeled) > 0:
		return fmt.Sprintf("container %s on %s lacks the orchestrator.workload-id label (created by an older version); redeploy %s",
			strings.Join(unlabeled, ", "), member.NodeID, name)
	case len(ordinals) > 0:
		return fmt.Sprintf("%s has no %s instance with ordinal %d (found %s)", name, t.ComposeService, t.Ordinal, strings.Join(ordinals, ", "))
	case member.Kind == types.KindStack:
		return fmt.Sprintf("node %s reports no %s container for stack %s", member.NodeID, t.ComposeService, name)
	}
	return fmt.Sprintf("node %s reports no container %s", member.NodeID, name)
}
