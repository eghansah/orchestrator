package meshidx

import (
	"reflect"
	"strings"
	"testing"
	"time"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

var now = time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

func node(subnet string) types.Node {
	return types.Node{Status: types.NodeHealthy, MeshSubnet: subnet}
}

func container(wlID, name, ip string) types.ActualContainer {
	return types.ActualContainer{WorkloadID: wlID, ContainerID: "id-" + name, Name: name, Status: "Up 2 minutes", MeshIP: ip}
}

func composeContainer(wlID, project, service string, number int, ip string) types.ActualContainer {
	c := container(wlID, project+"-"+service+"-"+string(rune('0'+number)), ip)
	c.ComposeProject, c.ComposeService, c.ComposeNumber = project, service, number
	return c
}

func stack(id, name, group, node string) types.Workload {
	return types.Workload{ID: id, Kind: types.KindStack, NodeID: node, GroupName: group, Stack: &types.ComposeStackSpec{Name: name}}
}

func standalone(id, name, group, node string) types.Workload {
	return types.Workload{ID: id, Kind: types.KindContainer, NodeID: node, GroupName: group, Container: &types.ContainerSpec{Name: name}}
}

func report(cs ...types.ActualContainer) types.ActualWorkloadState {
	return types.ActualWorkloadState{ReportedAt: now, Containers: cs}
}

func entries(idx Index) map[string][]string {
	m := map[string][]string{}
	for _, e := range idx.Entries {
		m[e.Name] = e.MeshIPs
	}
	return m
}

func TestBuildMeshEntriesExcludesStaleAndLostNodes(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{},
		Nodes: map[string]types.Node{
			"healthy": node("100.64.1.0/24"), "stale": node("100.64.2.0/24"),
			"lost":     {Status: types.NodeUnreachable, MeshSubnet: "100.64.3.0/24"},
			"draining": {Status: types.NodeDraining, MeshSubnet: "100.64.5.0/24"},
		},
	}
	actual := map[string]types.ActualWorkloadState{}
	for i, id := range []string{"healthy", "stale", "lost", "removed", "draining"} {
		wlID := "wl-" + id
		state.Workloads[wlID] = standalone(wlID, "web-"+string(rune('0'+i)), "web", id)
		actual[id] = report(container(wlID, "web-"+string(rune('0'+i)), "100.64."+string(rune('1'+i))+".2"))
	}
	stale := actual["stale"]
	stale.ReportedAt = now.Add(-MaxStateAge - time.Second)
	actual["stale"] = stale
	got := entries(Build(actual, state, now))
	if want := []string{"100.64.1.2", "100.64.5.2"}; !reflect.DeepEqual(got["web"], want) {
		t.Fatalf("web = %v, want %v (all: %v)", got["web"], want, got)
	}
	if _, ok := got["web-1"]; ok {
		t.Fatal("expired report still published")
	}
	if ips := got["web-0"]; !reflect.DeepEqual(ips, []string{"100.64.1.2"}) {
		t.Fatalf("instance web-0 = %v", ips)
	}
}

// A transient poll error leaves the last snapshot in place; it remains usable
// only until MaxStateAge.
func TestLastGoodSnapshotExpires(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{"w": standalone("w", "web", "", "n1")},
		Nodes:     map[string]types.Node{"n1": node("100.64.1.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{"n1": report(container("w", "web", "100.64.1.2"))}
	if got := entries(Build(actual, state, now.Add(MaxStateAge-time.Second))); len(got["web"]) != 1 {
		t.Fatalf("last good snapshot dropped before expiry: %v", got)
	}
	if got := entries(Build(actual, state, now.Add(MaxStateAge+time.Second))); len(got) != 0 {
		t.Fatalf("expired snapshot still published: %v", got)
	}
}

func TestRemovingReplicaIsNotPublished(t *testing.T) {
	wl := standalone("p-r0", "web-0", "web", "n1")
	wl.Phase = types.PhaseRemoving
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{wl.ID: wl},
		Nodes:     map[string]types.Node{"n1": node("100.64.1.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{"n1": report(container(wl.ID, "web-0", "100.64.1.2"))}
	if got := entries(Build(actual, state, now)); len(got) != 0 {
		t.Fatalf("removing replica remained in mesh DNS: %v", got)
	}
}

func TestComposeServicesGetSeparateRecords(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"shop":  stack("shop", "shop", "", "n1"),
			"other": stack("other", "other", "", "n2"),
		},
		Nodes: map[string]types.Node{"n1": node("100.64.1.0/24"), "n2": node("100.64.2.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{
		"n1": report(
			composeContainer("shop", "shop", "api", 1, "100.64.1.10"),
			composeContainer("shop", "shop", "api", 2, "100.64.1.11"),
			composeContainer("shop", "shop", "db", 1, "100.64.1.20"),
		),
		"n2": report(composeContainer("other", "other", "api", 1, "100.64.2.10")),
	}
	// Compose ps reports the same instances again under Stacks.
	n1 := actual["n1"]
	n1.Stacks = []types.ActualStack{{WorkloadID: "shop", Name: "shop", Services: n1.Containers}}
	actual["n1"] = n1
	idx := Build(actual, state, now)
	want := map[string][]string{
		"api.shop":    {"100.64.1.10", "100.64.1.11"},
		"api-1.shop":  {"100.64.1.10"},
		"api-2.shop":  {"100.64.1.11"},
		"db.shop":     {"100.64.1.20"},
		"db-1.shop":   {"100.64.1.20"},
		"api.other":   {"100.64.2.10"},
		"api-1.other": {"100.64.2.10"},
	}
	if got := entries(idx); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if len(idx.Problems) != 0 {
		t.Fatalf("unexpected problems: %v", idx.Problems)
	}
}

func TestReplicatedStackAggregatesUnderGroup(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"p":  {ID: "p", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "shop", Replicas: 2}},
			"c0": stack("c0", "shop-0", "shop", "n1"),
			"c1": stack("c1", "shop-1", "shop", "n2"),
		},
		Nodes: map[string]types.Node{"n1": node("100.64.1.0/24"), "n2": node("100.64.2.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{
		"n1": report(composeContainer("c0", "shop-0", "api", 1, "100.64.1.10")),
		"n2": report(composeContainer("c1", "shop-1", "api", 1, "100.64.2.10")),
	}
	got := entries(Build(actual, state, now))
	want := map[string][]string{
		"api.shop":     {"100.64.1.10", "100.64.2.10"},
		"api.shop-0":   {"100.64.1.10"},
		"api-1.shop-0": {"100.64.1.10"},
		"api.shop-1":   {"100.64.2.10"},
		"api-1.shop-1": {"100.64.2.10"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if _, ok := got["api-1.shop"]; ok {
		t.Fatal("cross-stack ordinal alias api-1.shop published")
	}
}

func TestRecreatedContainerChangesAnswer(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{"w": standalone("w", "web", "", "n1")},
		Nodes:     map[string]types.Node{"n1": node("100.64.1.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{"n1": report(container("w", "web", "100.64.1.2"))}
	if got := entries(Build(actual, state, now)); !reflect.DeepEqual(got["web"], []string{"100.64.1.2"}) {
		t.Fatalf("before: %v", got)
	}
	recreated := container("w", "web", "100.64.1.7")
	recreated.ContainerID = "new-id"
	actual["n1"] = report(recreated)
	if got := entries(Build(actual, state, now)); !reflect.DeepEqual(got["web"], []string{"100.64.1.7"}) {
		t.Fatalf("after recreation: %v", got)
	}
}

func TestIneligibleInstancesProduceNoRecords(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"w":     standalone("w", "web", "", "n1"),
			"moved": standalone("moved", "moved", "", "n2"),
			"shop":  stack("shop", "shop", "", "n1"),
		},
		Nodes: map[string]types.Node{"n1": node("100.64.1.0/24"), "n2": node("100.64.2.0/24")},
	}
	stopped := container("w", "web", "100.64.1.2")
	stopped.Status = "Exited (0) 1 minute ago"
	outOfSubnet := container("w", "web", "100.64.9.2")
	outOfSubnet.ContainerID = "x"
	manual := container("w", "manual", "100.64.1.3") // copied label, different container
	unknown := container("ghost", "ghost", "100.64.1.4")
	invalid := container("w", "web", "not-an-ip")
	invalid.ContainerID = "y"
	misplaced := container("moved", "moved", "100.64.1.5") // Raft assigns it to n2
	noService := composeContainer("shop", "shop", "", 1, "100.64.1.6")
	asStandalone := composeContainer("w", "shop", "web", 1, "100.64.1.8") // compose container with a standalone's ID
	asStandalone.Name = "web"
	actual := map[string]types.ActualWorkloadState{"n1": report(stopped, outOfSubnet, manual, unknown, invalid, misplaced, noService, asStandalone)}
	if got := entries(Build(actual, state, now)); len(got) != 0 {
		t.Fatalf("ineligible instances published: %v", got)
	}
}

func TestConflictingOwnersAreSuppressedWithDiagnostic(t *testing.T) {
	state := internraft.ClusterState{
		Workloads: map[string]types.Workload{
			"g0":     standalone("g0", "web-0", "web", "n1"),
			"single": standalone("single", "web-0", "", "n2"), // pre-existing ambiguous name
			"api":    standalone("api", "API", "", "n1"),
			"bad":    standalone("bad", "my_svc", "", "n1"),
		},
		Nodes: map[string]types.Node{"n1": node("100.64.1.0/24"), "n2": node("100.64.2.0/24")},
	}
	actual := map[string]types.ActualWorkloadState{
		"n1": report(container("g0", "web-0", "100.64.1.2"), container("api", "API", "100.64.1.3"), container("bad", "my_svc", "100.64.1.4")),
		"n2": report(container("single", "web-0", "100.64.2.2")),
	}
	idx := Build(actual, state, now)
	got := entries(idx)
	if _, ok := got["web-0"]; ok {
		t.Fatalf("ambiguous web-0 published: %v", got)
	}
	if !reflect.DeepEqual(got["web"], []string{"100.64.1.2"}) || !reflect.DeepEqual(got["api"], []string{"100.64.1.3"}) {
		t.Fatalf("unambiguous records missing or not lowercased: %v", got)
	}
	joined := strings.Join(idx.Problems, "\n")
	if !strings.Contains(joined, `"web-0" is claimed by`) || !strings.Contains(joined, `"my_svc"`) {
		t.Fatalf("missing diagnostics: %v", idx.Problems)
	}
}

func TestValidateName(t *testing.T) {
	for name, ok := range map[string]bool{
		"web": true, "api-1.shop-0": true, "a": true,
		"-web": false, "web-": false, "my_svc": false, "a..b": false, "": false,
		strings.Repeat("a", 64): false, strings.Repeat("a.", 123) + "a": true, strings.Repeat("a.", 124) + "a": false,
	} {
		if err := ValidateName(name); (err == nil) != ok {
			t.Errorf("ValidateName(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}

func TestNameConflict(t *testing.T) {
	state := internraft.ClusterState{Workloads: map[string]types.Workload{
		"group": {ID: "group", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "web", Replicas: 3}},
		"child": standalone("child", "web-0", "web", "n1"),
		"shop":  stack("shop", "shop", "", "n1"),
	}}
	for _, tc := range []struct {
		wl       types.Workload
		conflict bool
	}{
		{standalone("new", "web-1", "", ""), true}, // collides with replica instance name
		{standalone("new", "WEB", "", ""), true},
		{standalone("new", "web-3", "", ""), false},
		{standalone("new", "shop", "", ""), false}, // stacks and containers use separate name spaces
		{stack("new", "shop", "", ""), true},
		{types.Workload{ID: "new", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "web", Replicas: 2}}, false},
		{types.Workload{ID: "new", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "we", Replicas: 2}}, false},
		{standalone("child", "web-0", "web", "n1"), false}, // replica children are covered by the parent
	} {
		if err := NameConflict(state, tc.wl); (err != nil) != tc.conflict {
			t.Errorf("NameConflict(%s) = %v, want conflict=%v", tc.wl.Name(), err, tc.conflict)
		}
	}
}
