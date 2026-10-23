package meshidx

import (
	"reflect"
	"strings"
	"testing"
	"time"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// headlessCluster has replica group payments (3 replicas over two nodes),
// replicated stack shop (2 stack replicas, api x2 + db), and singleton web.
func headlessCluster() (internraft.ClusterState, map[string]types.ActualWorkloadState) {
	state := internraft.ClusterState{
		Nodes: map[string]types.Node{"n1": node("100.64.1.0/24"), "n2": node("100.64.2.0/24")},
		Workloads: map[string]types.Workload{
			"pay":       {ID: "pay", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "payments", Replicas: 3}},
			"pay-r0":    standalone("pay-r0", "payments-0", "payments", "n1"),
			"pay-r1":    standalone("pay-r1", "payments-1", "payments", "n2"),
			"pay-r2":    standalone("pay-r2", "payments-2", "payments", "n2"),
			"shop":      {ID: "shop", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "shop", Replicas: 2}},
			"shop-r0":   stack("shop-r0", "shop-0", "shop", "n1"),
			"shop-r1":   stack("shop-r1", "shop-1", "shop", "n2"),
			"web":       standalone("web", "web", "", "n1"),
			"unrelated": standalone("unrelated", "payments-2", "", "n1"), // reuses a display name
		},
		HeadlessServices: map[string]types.HeadlessService{},
	}
	actual := map[string]types.ActualWorkloadState{
		"n1": report(
			container("pay-r0", "payments-0", "100.64.1.10"),
			composeContainer("shop-r0", "shop-0", "api", 1, "100.64.1.20"),
			composeContainer("shop-r0", "shop-0", "api", 2, "100.64.1.21"),
			composeContainer("shop-r0", "shop-0", "db", 1, "100.64.1.22"),
			container("web", "web", "100.64.1.30"),
			container("unrelated", "payments-2", "100.64.1.40"),
		),
		"n2": report(
			container("pay-r1", "payments-1", "100.64.2.11"),
			container("pay-r2", "payments-2", "100.64.2.12"),
			composeContainer("shop-r1", "shop-1", "api", 1, "100.64.2.20"),
		),
	}
	return state, actual
}

func alias(name string, t types.HeadlessTarget) types.HeadlessService {
	return types.HeadlessService{ID: "hs-" + name, Name: name, ContainerPort: 8080, Target: t}
}

func TestHeadlessGroupAndPinnedTargets(t *testing.T) {
	state, actual := headlessCluster()
	for _, hs := range []types.HeadlessService{
		alias("payments-internal", types.HeadlessTarget{WorkloadName: "payments", Selection: types.HeadlessGroup}),
		alias("payments-pinned", types.HeadlessTarget{WorkloadName: "payments", Selection: types.HeadlessReplica, ReplicaIndex: 2}),
		alias("shop-api", types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessGroup, ComposeService: "api"}),
		alias("shop-api-pinned", types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessReplica, ReplicaIndex: 0, ComposeService: "api", Ordinal: 1}),
		alias("Web-Alias", types.HeadlessTarget{WorkloadName: "web", Selection: types.HeadlessReplica}),
	} {
		state.HeadlessServices[hs.ID] = hs
	}
	got := entries(Build(actual, state, now))
	for name, want := range map[string][]string{
		"payments-internal": {"100.64.1.10", "100.64.2.11", "100.64.2.12"},
		"payments-pinned":   {"100.64.2.12"}, // not the unrelated "payments-2" at .40, not the group
		"shop-api":          {"100.64.1.20", "100.64.1.21", "100.64.2.20"},
		"shop-api-pinned":   {"100.64.1.20"},
		"web-alias":         {"100.64.1.30"},
		"payments":          {"100.64.1.10", "100.64.2.11", "100.64.2.12"}, // automatic names unchanged
		"api.shop":          {"100.64.1.20", "100.64.1.21", "100.64.2.20"},
	} {
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
}

func TestPinnedAliasFollowsRecreationRedeployAndNeverRedirects(t *testing.T) {
	state, actual := headlessCluster()
	hs := alias("payments-pinned", types.HeadlessTarget{WorkloadName: "payments", Selection: types.HeadlessReplica, ReplicaIndex: 2})
	state.HeadlessServices[hs.ID] = hs

	// Rescheduled to n1 with a new IP.
	moved := state.Workloads["pay-r2"]
	moved.NodeID = "n1"
	state.Workloads["pay-r2"] = moved
	n1 := actual["n1"]
	recreated := container("pay-r2", "payments-2", "100.64.1.99")
	recreated.ContainerID = "recreated"
	n1.Containers = append(n1.Containers, recreated)
	actual["n1"] = n1
	actual["n2"] = report(container("pay-r1", "payments-1", "100.64.2.11"))
	if got := entries(Build(actual, state, now)); !reflect.DeepEqual(got["payments-pinned"], []string{"100.64.1.99"}) {
		t.Fatalf("after move: %v", got["payments-pinned"])
	}

	// Scaled away: configured, NOERROR-empty, never another replica.
	parent := state.Workloads["pay"]
	spec := *parent.Container
	spec.Replicas = 2
	parent.Container = &spec
	state.Workloads["pay"] = parent
	got := entries(Build(actual, state, now))
	if ips, ok := got["payments-pinned"]; !ok || len(ips) != 0 {
		t.Fatalf("scaled-away alias = %v (present=%v), want configured with no endpoints", ips, ok)
	}

	// Removed: configured but unbound, never another workload's replica.
	delete(state.Workloads, "pay")
	if ips := entries(Build(actual, state, now))["payments-pinned"]; len(ips) != 0 {
		t.Fatalf("alias resolved with its workload removed: %v", ips)
	}
	if got := ExplainUnavailable(actual, state, hs.Target, now); !strings.Contains(got, `no container workload named "payments"`) {
		t.Fatalf("explanation: %q", got)
	}

	// Redeployed under the same kind and name (a new ID): the alias rebinds,
	// still pinned to replica 2 of the new deployment.
	state.Workloads["new-pay"] = types.Workload{ID: "new-pay", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "payments", Replicas: 3}}
	state.Workloads["new-pay-r2"] = standalone("new-pay-r2", "payments-2", "payments", "n2")
	state.Workloads["new-pay-r1"] = standalone("new-pay-r1", "payments-1", "payments", "n2")
	actual["n2"] = report(container("new-pay-r1", "payments-1", "100.64.2.11"), container("new-pay-r2", "payments-2", "100.64.2.50"))
	if ips := entries(Build(actual, state, now))["payments-pinned"]; !reflect.DeepEqual(ips, []string{"100.64.2.50"}) {
		t.Fatalf("alias after redeploy = %v, want the new replica 2 only", ips)
	}
}

func TestLegacyIDTargetStillResolves(t *testing.T) {
	state, actual := headlessCluster()
	state.HeadlessServices["old"] = alias("legacy", types.HeadlessTarget{WorkloadID: "pay", Selection: types.HeadlessReplica, ReplicaIndex: 1})
	if ips := entries(Build(actual, state, now))["legacy"]; !reflect.DeepEqual(ips, []string{"100.64.2.11"}) {
		t.Fatalf("legacy alias = %v", ips)
	}
}

func TestDuplicateWorkloadNamesLeaveAliasUnbound(t *testing.T) {
	state, actual := headlessCluster()
	state.Workloads["web2"] = standalone("web2", "web", "", "n2") // pre-existing duplicate
	target := types.HeadlessTarget{WorkloadName: "web", Selection: types.HeadlessGroup}
	if got := ResolveTarget(state, target, EligibleInstances(actual, state, now)); len(got) != 0 {
		t.Fatalf("ambiguous name resolved to %v", got)
	}
	if got := ExplainUnavailable(actual, state, target, now); !strings.Contains(got, "2 container workloads are named") {
		t.Fatalf("explanation: %q", got)
	}
}

func TestValidateHeadless(t *testing.T) {
	state, _ := headlessCluster()
	state.HeadlessServices["existing"] = alias("taken", types.HeadlessTarget{WorkloadName: "web", Selection: types.HeadlessGroup})
	group := types.HeadlessTarget{WorkloadName: "payments", Selection: types.HeadlessGroup}
	for _, tc := range []struct {
		hs  types.HeadlessService
		err string
	}{
		{alias("ok-alias", group), ""},
		{alias("TAKEN", group), "already used by headless service"},
		{alias("payments-1", group), "collides with the mesh name of workload"},
		{alias("web", group), "collides"},
		{alias("api.shop", group), "single DNS label"},
		{alias("bad_name", group), "single DNS label"},
		{alias("x", types.HeadlessTarget{WorkloadName: "gone", Selection: types.HeadlessGroup}), `no container workload named "gone"`},
		{alias("x", types.HeadlessTarget{WorkloadName: "payments-1", Selection: types.HeadlessGroup}), `no container workload named "payments-1"`},
		{alias("x", types.HeadlessTarget{WorkloadName: "payments", Selection: types.HeadlessReplica, ReplicaIndex: 3}), "outside 0-2"},
		{alias("x", types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessGroup}), "requires its compose service"},
		{alias("x", types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessReplica, ComposeService: "api"}), "ordinal"},
		{alias("x", types.HeadlessTarget{WorkloadName: "web", Selection: types.HeadlessGroup, ComposeService: "api"}), "only to stacks"},
		{alias("x", types.HeadlessTarget{WorkloadName: "web", Selection: "all"}), "selection must be"},
	} {
		err := ValidateHeadless(state, tc.hs)
		if (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s %+v: err = %v, want %q", tc.hs.Name, tc.hs.Target, err, tc.err)
		}
	}
	// The workload submission path rejects names an alias already holds.
	state.HeadlessServices["a"] = alias("cache-1", group)
	if err := NameConflict(state, types.Workload{ID: "new", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "cache", Replicas: 2}}); err == nil ||
		!strings.Contains(err.Error(), "headless service") {
		t.Fatalf("workload colliding with an alias: %v", err)
	}
}

func TestExplainUnavailable(t *testing.T) {
	state, actual := headlessCluster()
	explain := func(tg types.HeadlessTarget) string { return ExplainUnavailable(actual, state, tg, now) }
	web := types.HeadlessTarget{WorkloadName: "web", Selection: types.HeadlessGroup}

	// Running but created before mesh attachment.
	noIP := container("web", "web", "")
	actual["n1"] = report(noIP)
	if got := explain(web); !strings.Contains(got, "has no mesh0 address") {
		t.Errorf("no mesh IP: %q", got)
	}
	// Compose service from an older version: no workload identity label.
	old := composeContainer("", "shop-0", "api", 1, "100.64.1.20")
	actual["n1"] = report(old)
	if got := explain(types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessReplica, ReplicaIndex: 0, ComposeService: "api", Ordinal: 1}); !strings.Contains(got, "lacks the orchestrator.workload-id label") {
		t.Errorf("unlabeled compose: %q", got)
	}
	// Wrong ordinal is named, not hidden.
	actual["n1"] = report(composeContainer("shop-r0", "shop-0", "api", 1, "100.64.1.20"))
	if got := explain(types.HeadlessTarget{WorkloadKind: types.KindStack, WorkloadName: "shop", Selection: types.HeadlessReplica, ReplicaIndex: 0, ComposeService: "api", Ordinal: 3}); !strings.Contains(got, "ordinal 3 (found 1)") {
		t.Errorf("ordinal: %q", got)
	}
	// Stopped, stale report, out-of-subnet IP.
	stopped := container("web", "web", "100.64.1.30")
	stopped.Status = "Exited (1)"
	actual["n1"] = report(stopped)
	if got := explain(web); !strings.Contains(got, "not running") {
		t.Errorf("stopped: %q", got)
	}
	actual["n1"] = report(container("web", "web", "10.4.0.9"))
	if got := explain(web); !strings.Contains(got, "outside node n1's subnet") {
		t.Errorf("subnet: %q", got)
	}
	stale := report(container("web", "web", "100.64.1.30"))
	stale.ReportedAt = now.Add(-5 * time.Minute)
	actual["n1"] = stale
	if got := explain(web); !strings.Contains(got, "last state report is 5m0s old") {
		t.Errorf("stale: %q", got)
	}
	delete(actual, "n1")
	if got := explain(web); !strings.Contains(got, "no state report from node n1") {
		t.Errorf("missing report: %q", got)
	}
}
