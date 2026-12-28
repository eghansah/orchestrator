package wlmtls

import (
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/meshidx"
	"github.com/eghansah/orchestrator/internal/proxycfg"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

func container(id, name string, ports ...uint32) types.Workload {
	spec := &types.ContainerSpec{Name: name}
	for _, p := range ports {
		spec.Ports = append(spec.Ports, types.PortMapping{ContainerPort: p, Protocol: "tcp"})
	}
	return types.Workload{ID: id, Kind: types.KindContainer, Container: spec, NodeID: "n1", Phase: types.PhaseRunning}
}

func testState(mode types.MTLSMode) internraft.ClusterState {
	return internraft.ClusterState{
		MTLS:      &types.MTLSSettings{Mode: mode},
		Workloads: map[string]types.Workload{"c": container("c", "checkout"), "p": container("p", "payments", 9000)},
		Nodes:     map[string]types.Node{"n1": {ID: "n1", Status: types.NodeHealthy, DataIP: "192.0.2.1"}},
		Services: map[string]types.Service{"s": {Name: "pay", ContainerFQDN: "payments",
			ContainerPort: 9000, SystemPort: 40000}},
	}
}

func TestAllowedCallers(t *testing.T) {
	state := testState(types.MTLSStrict)
	if got := AllowedCallers(state, "payments"); len(got) != 1 || got[0] != AnyWorkload {
		t.Errorf("default = %v", got)
	}
	state.MTLS.DefaultCallers = types.MTLSCallersNone
	if got := AllowedCallers(state, "payments"); len(got) != 0 {
		t.Errorf("default none = %v", got)
	}
	state.MTLSPolicies = map[string]types.MTLSPolicy{"payments": {RestrictCallers: true, AllowedCallers: []string{"ingress", "checkout"}}}
	if got := strings.Join(AllowedCallers(state, "payments"), ","); got != "checkout,system:ingress" {
		t.Errorf("restricted = %s", got)
	}
}

func TestProhibitedOptOutHasNoEffect(t *testing.T) {
	state := testState(types.MTLSStrict)
	state.MTLSPolicies = map[string]types.MTLSPolicy{"payments": {InboundOptOut: true}}
	if !PolicyFor(state, "payments").OptedOut {
		t.Fatal("opt-out not effective")
	}
	state.MTLS.ProhibitOptOut = true
	if PolicyFor(state, "payments").OptedOut {
		t.Fatal("a prohibited opt-out stayed effective")
	}
}

func TestUnsupported(t *testing.T) {
	udp := container("u", "dns")
	udp.Container.Ports = []types.PortMapping{{ContainerPort: 53, Protocol: "udp"}}
	mount := func(src string) types.Workload {
		w := container("m", "m")
		w.Container.Volumes = []types.VolumeMount{{Source: src, Target: "/x"}}
		return w
	}
	for name, wl := range map[string]types.Workload{
		"stack": {Kind: types.KindStack, Stack: &types.ComposeStackSpec{}}, "udp": udp,
		"root": mount("/"), "socket": mount("/run/x.sock"),
		"data dir": mount("/var/lib/orch/mtls"), "above data dir": mount("/var/lib"),
	} {
		if Unsupported(wl, "/var/lib/orch") == "" {
			t.Errorf("%s: reported as protectable", name)
		}
	}
	for _, wl := range []types.Workload{container("a", "a", 80), mount("named-volume"), mount("/srv/data")} {
		if why := Unsupported(wl, "/var/lib/orch"); why != "" {
			t.Errorf("%+v: %s", wl.Container.Volumes, why)
		}
	}
}

func TestEnforcement(t *testing.T) {
	ok := &types.ReplicaMTLS{ProxyRunning: true, Isolated: true, RequiresTLS: true, Applied: "a", Wanted: "a"}
	wl := container("p", "payments", 9000)
	check := func(mode types.MTLSMode, edit func(*types.ReplicaMTLS), want string) {
		t.Helper()
		var r *types.ReplicaMTLS
		if edit != nil {
			c := *ok
			edit(&c)
			r = &c
		}
		if got, reason := Enforcement(testState(mode), wl, r); got != want {
			t.Errorf("mode %s: got %s (%s), want %s", mode, got, reason, want)
		}
	}
	keep := func(*types.ReplicaMTLS) {}
	check(types.MTLSStrict, keep, Enforced)
	check(types.MTLSStrict, nil, NotEnforced) // includes nodes that predate the feature
	check(types.MTLSOff, keep, NotEnforced)
	check(types.MTLSPermissive, keep, Permissive)
	check(types.MTLSStrict, func(r *types.ReplicaMTLS) { r.Isolated = false }, NotEnforced)
	check(types.MTLSStrict, func(r *types.ReplicaMTLS) { r.ProxyRunning = false }, NotEnforced)
	check(types.MTLSStrict, func(r *types.ReplicaMTLS) { r.RequiresTLS = false }, NotEnforced)
	check(types.MTLSStrict, func(r *types.ReplicaMTLS) { r.Applied = "old" }, NotEnforced)
}

func TestNeedsRenewal(t *testing.T) {
	ca, next := newCA(t), newCA(t)
	id := issue(t, ca, "payments", time.Hour)
	now := time.Now()
	if NeedsRenewal([]byte(id.bundle), "payments", "payments-id", ca, time.Minute, now) {
		t.Error("fresh certificate")
	}
	for name, got := range map[string]bool{
		"near expiry":    NeedsRenewal([]byte(id.bundle), "payments", "payments-id", ca, 2*time.Hour, now),
		"other identity": NeedsRenewal([]byte(id.bundle), "ledger", "payments-id", ca, time.Minute, now),
		"new signing CA": NeedsRenewal([]byte(id.bundle), "payments", "payments-id", next, time.Minute, now),
		"missing":        NeedsRenewal(nil, "payments", "payments-id", ca, time.Minute, now),
	} {
		if !got {
			t.Errorf("%s: not renewed", name)
		}
	}
}

func TestServerNameDoesNotCollide(t *testing.T) {
	seen := map[string]string{}
	for _, id := range []string{"a-b", "a+b", "A-b", "a_b", "a.b"} {
		n := ServerName(id)
		if other, ok := seen[n]; ok {
			t.Errorf("%q and %q share %s", id, other, n)
		}
		seen[n] = id
	}
}

type fakeVIPs map[string]int

func (f fakeVIPs) Index(name string) (int, bool) {
	if i, ok := f[name]; ok {
		return i, true
	}
	f[name] = len(f)
	return f[name], true
}

func TestBuildPlanTransport(t *testing.T) {
	now := time.Now()
	base := proxycfg.Config{
		MeshEntries: []meshidx.MeshEntry{{Name: "payments", MeshIPs: []string{"172.29.1.5"}}},
		Entries:     []proxycfg.Entry{{ServiceName: "pay", SystemPort: 40000, NodeDataIP: "192.0.2.1", ContainerPort: 9000}},
	}
	for _, tc := range []struct {
		mode    types.MTLSMode
		proxied bool
		wantTLS bool
	}{
		// Strict never falls back to plaintext, proxy seen or not.
		{types.MTLSStrict, false, true}, {types.MTLSStrict, true, true},
		{types.MTLSPermissive, false, false}, {types.MTLSPermissive, true, true},
	} {
		c := types.ActualContainer{WorkloadID: "p", Name: "payments", Status: "Up", MeshIP: "172.29.1.5"}
		if tc.proxied {
			c.MTLS = &types.ReplicaMTLS{ProxyRunning: true}
		}
		actual := map[string]types.ActualWorkloadState{"n1": {ReportedAt: now, Containers: []types.ActualContainer{c}}}
		plan := BuildPlan(testState(tc.mode), actual, "n1", base, fakeVIPs{}, now)
		out, dns := plan.ForSubnet(base, func(i int) string { return "10.231.0." + string(rune('0'+i)) })
		if len(out) != 2 {
			t.Fatalf("destinations = %+v", out)
		}
		for _, o := range out {
			if len(o.Servers) != 1 || o.Servers[0].Address != "172.29.1.5:9000" || (o.Servers[0].TLSName != "") != tc.wantTLS {
				t.Errorf("%s proxied=%t %s: servers %+v", tc.mode, tc.proxied, o.Name, o.Servers)
			}
		}
		if dns.MeshEntries[0].MeshIPs[0] == "172.29.1.5" || dns.Entries[0].NodeDataIP == "192.0.2.1" {
			t.Errorf("DNS still answers real addresses: %+v", dns)
		}
	}
}

func TestRenderRefusesInjection(t *testing.T) {
	cfg := calleeConfig("payments", 9000, Inbound{RequireTLS: true, Callers: []string{"a\n    server x 1.2.3.4:1"}})
	if _, err := RenderHAProxy(cfg, nil); err == nil {
		t.Fatal("a caller name with a newline was rendered")
	}
}
