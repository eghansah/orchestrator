package control

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// reserved adds up what the workloads assigned to each node reserve there.
// Workloads that set no limits reserve nothing, and neither does a stopped one
// or a replica parent, which never runs itself. Those in without are left out.
func reserved(state internraft.ClusterState, without ...string) map[string]types.Resources {
	out := make(map[string]types.Resources)
	for _, wl := range state.Workloads {
		if wl.NodeID == "" || wl.Phase == types.PhaseStopped || isReplicaParent(wl) || slices.Contains(without, wl.ID) {
			continue
		}
		out[wl.NodeID] = out[wl.NodeID].Add(wl.Reserves())
	}
	return out
}

// Reserved is what the workloads on each node reserve there.
func Reserved(state internraft.ClusterState) map[string]types.Resources { return reserved(state) }

func capacity(n types.Node) types.Resources {
	return types.Resources{CPUMillis: uint64(n.Resources.CPUCores) * 1000, MemoryBytes: n.Resources.MemoryBytes}
}

// fits reports whether n has room for need beside what is used. A node that
// has not reported its size has no room for anything that asks for some.
func fits(n types.Node, used, need types.Resources) bool {
	total, after := capacity(n), used.Add(need)
	return (need.CPUMillis == 0 || after.CPUMillis <= total.CPUMillis) &&
		(need.MemoryBytes == 0 || after.MemoryBytes <= total.MemoryBytes)
}

// fill is how full the fuller of CPU and memory would be.
func fill(n types.Node, after types.Resources) float64 {
	total := capacity(n)
	var f float64
	if total.CPUMillis > 0 {
		f = float64(after.CPUMillis) / float64(total.CPUMillis)
	}
	if total.MemoryBytes > 0 {
		f = max(f, float64(after.MemoryBytes)/float64(total.MemoryBytes))
	}
	return f
}

// free describes what n has left of the kinds need asks for.
func free(n types.Node, used, need types.Resources) string {
	total := capacity(n)
	var parts []string
	if need.CPUMillis > 0 {
		parts = append(parts, types.FormatCPUs(total.CPUMillis-min(total.CPUMillis, used.CPUMillis))+" CPUs")
	}
	if need.MemoryBytes > 0 {
		parts = append(parts, types.FormatMemory(total.MemoryBytes-min(total.MemoryBytes, used.MemoryBytes))+" of memory")
	}
	return strings.Join(parts, " and ")
}

// canShare reports whether two instances of wl can run on one node. Those
// with volumes would write to the same data, and a compose file that names a
// container or uses the host's network can only be up once.
func canShare(wl types.Workload) bool {
	if hasVolumes(wl) {
		return false
	}
	if wl.Stack != nil {
		var doc struct {
			Services map[string]struct {
				ContainerName string `yaml:"container_name"`
				NetworkMode   string `yaml:"network_mode"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(wl.Stack.ComposeYAML), &doc); err != nil {
			return false
		}
		for _, svc := range doc.Services {
			if svc.ContainerName != "" || svc.NetworkMode == "host" {
				return false
			}
		}
	}
	return true
}

// selectNode picks a healthy node outside excluded with room for wl. Replicas
// spread out first: a node running fewer of wl's siblings wins. After that a
// workload that reserves something goes where it leaves the most room, and
// ties go to the node with the fewest workloads and then the lowest ID, so
// placement is deterministic.
func selectNode(state internraft.ClusterState, wl types.Workload, excluded map[string]bool, without ...string) (types.Node, error) {
	need := wl.Reserves()
	load, siblings := make(map[string]int), make(map[string]int)
	for _, other := range state.Workloads {
		if other.NodeID == "" || slices.Contains(without, other.ID) {
			continue
		}
		load[other.NodeID]++
		if wl.GroupName != "" && other.GroupName == wl.GroupName && other.ID != wl.ID {
			siblings[other.NodeID]++
		}
	}
	used := reserved(state, without...)
	var (
		best     *types.Node
		bestFill float64
		full     []string
	)
	for _, id := range slices.Sorted(maps.Keys(state.Nodes)) {
		n := state.Nodes[id]
		if n.Status != types.NodeHealthy || excluded[id] {
			continue
		}
		if !fits(n, used[id], need) {
			full = append(full, fmt.Sprintf("%s has %s free", id, free(n, used[id], need)))
			continue
		}
		var f float64
		if !need.IsZero() {
			f = fill(n, used[id].Add(need))
		}
		if best == nil || cmp.Or(cmp.Compare(siblings[id], siblings[best.ID]), cmp.Compare(f, bestFill),
			cmp.Compare(load[id], load[best.ID])) < 0 {
			best, bestFill = &n, f
		}
	}
	switch {
	case best != nil:
		return *best, nil
	case len(full) > 0:
		return types.Node{}, fmt.Errorf("no node has room for %s: %s", need, strings.Join(full, "; "))
	}
	return types.Node{}, errors.New("no healthy nodes available")
}

// checkResources refuses a compose file whose limits cannot be read, as they
// would otherwise be left out of placement without a word.
func checkResources(wl types.Workload) error {
	var err error
	switch {
	case wl.Container != nil:
		err = types.ValidateLimits(wl.Container.CPUMillis, wl.Container.MemoryBytes)
	case wl.Stack != nil:
		_, err = types.ComposeResources(wl.Stack.ComposeYAML)
	}
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// roomOnNode reports an error unless next can take old's place on its node.
func (s *Server) roomOnNode(old, next types.Workload) error {
	state := s.peer.State()
	need := next.Reserves()
	n, ok := state.Nodes[old.NodeID]
	if !ok || need.IsZero() {
		return nil
	}
	used := reserved(state, old.ID)[n.ID]
	// Asking for no more than before is never refused, so a workload can be
	// shrunk on a node that is already over.
	was := old.Reserves()
	if (need.CPUMillis <= was.CPUMillis && need.MemoryBytes <= was.MemoryBytes) || fits(n, used, need) {
		return nil
	}
	return fmt.Errorf("node %s has no room for %s: it has %s free", n.ID, need, free(n, used, need))
}

// CheckCapacity reports an error unless one instance of next would find a node
// once the workloads of its name are gone. Callers that replace a workload by
// removing it first ask this before removing anything.
func (s *Server) CheckCapacity(next types.Workload) error {
	if err := checkResources(next); err != nil {
		return err
	}
	need := next.Reserves()
	if need.IsZero() {
		return nil
	}
	state := s.peer.State()
	var replaced []string
	for id, wl := range state.Workloads {
		if wl.Name() == next.Name() || wl.GroupName == next.Name() {
			replaced = append(replaced, id)
		}
	}
	if _, err := selectNode(state, next, nil, replaced...); err != nil {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return nil
}
