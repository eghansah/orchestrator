package nerdctl

import (
	"slices"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestNetworkMatches(t *testing.T) {
	detail := &NetworkDetail{}
	detail.IPAM.Config = []struct {
		Subnet  string `json:"Subnet"`
		Gateway string `json:"Gateway"`
	}{
		{Subnet: "100.64.3.0/24", Gateway: "100.64.3.1"},
	}
	if !networkMatches(detail, "100.64.3.0/24") {
		t.Error("expected match for declared subnet")
	}
	if networkMatches(detail, "100.64.9.0/24") {
		t.Error("expected no match for a different subnet")
	}
	if networkMatches(&NetworkDetail{}, "100.64.3.0/24") {
		t.Error("expected no match when IPAM has no config")
	}
}

func TestBuildEnsureMeshNetworkArgs(t *testing.T) {
	args := buildEnsureMeshNetworkArgs("mesh0", "100.64.3.0/24", "100.64.3.1", 1380)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"network create",
		"--internal",
		"--subnet 100.64.3.0/24",
		"--gateway 100.64.3.1",
		"--label orchestrator.mesh=100.64.3.0/24",
		"--opt com.docker.network.driver.mtu=1380",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	if args[len(args)-1] != "mesh0" {
		t.Errorf("network name should be the final arg: %v", args)
	}

	// mtu <= 0 omits the --opt flag entirely.
	noMTU := buildEnsureMeshNetworkArgs("mesh0", "100.64.3.0/24", "100.64.3.1", 0)
	if strings.Contains(strings.Join(noMTU, " "), "--opt") {
		t.Errorf("did not expect --opt when mtu <= 0: %v", noMTU)
	}
}

// nativeBridgeFixture mirrors real `nerdctl network inspect --mode native`
// output (captured locally against nerdctl v2.3.1) for a bridge-plugin-first
// CNI conflist, with isGateway/ipMasq/routes toggled per case.
func nativeBridgeFixture(bridge string, isGateway, ipMasq bool, routes string) string {
	gw := "false"
	if isGateway {
		gw = "true"
	}
	masq := "false"
	if ipMasq {
		masq = "true"
	}
	ipamRoutes := ""
	if routes != "" {
		ipamRoutes = `"routes":` + routes + `,`
	}
	return `[{"CNI":{"cniVersion":"1.0.0","name":"mesh0","plugins":[` +
		`{"type":"bridge","bridge":"` + bridge + `","isGateway":` + gw + `,"ipMasq":` + masq + `,` +
		`"ipam":{"type":"host-local",` + ipamRoutes + `"ranges":[[{"subnet":"100.64.3.0/24","gateway":"100.64.3.1"}]]}},` +
		`{"type":"portmap"},{"type":"firewall"},{"type":"tuning"}]},` +
		`"File":"/home/u/.config/cni/net.d/orchestrator/nerdctl-mesh0.conflist"}]`
}

func TestParseNetworkNative(t *testing.T) {
	// Non-internal network (isGateway+ipMasq true): what a pre-fix mesh0
	// looked like, and what "bridge" itself looks like today.
	nonInternal := nativeBridgeFixture("nerdctl0", true, true, `[{"dst":"0.0.0.0/0"}]`)
	got, err := parseNetworkNative([]byte(nonInternal))
	if err != nil {
		t.Fatalf("parseNetworkNative: %v", err)
	}
	if got.BridgeDevice != "nerdctl0" {
		t.Errorf("BridgeDevice = %q, want nerdctl0", got.BridgeDevice)
	}
	if got.Internal {
		t.Error("expected Internal=false for isGateway+ipMasq true")
	}
	if len(got.Routes) != 1 || got.Routes[0].Dst != "0.0.0.0/0" || got.Routes[0].GW != "" {
		t.Errorf("Routes = %+v, want single 0.0.0.0/0 with no gw", got.Routes)
	}
	if got.File != "/home/u/.config/cni/net.d/orchestrator/nerdctl-mesh0.conflist" {
		t.Errorf("File = %q, want the fixture's conflist path", got.File)
	}

	// Internal network (isGateway+ipMasq false/absent): what EnsureMeshNetwork
	// now creates — no ipam routes until patchMeshConflist injects the mesh one.
	internal := nativeBridgeFixture("br-97e2870148d4", false, false, "")
	got, err = parseNetworkNative([]byte(internal))
	if err != nil {
		t.Fatalf("parseNetworkNative: %v", err)
	}
	if got.BridgeDevice != "br-97e2870148d4" {
		t.Errorf("BridgeDevice = %q, want br-97e2870148d4", got.BridgeDevice)
	}
	if !got.Internal {
		t.Error("expected Internal=true for isGateway+ipMasq false")
	}
	if len(got.Routes) != 0 {
		t.Errorf("Routes = %+v, want none for a fresh internal network", got.Routes)
	}

	// Patched internal network: the mesh route is visible to the staleness check.
	patched := nativeBridgeFixture("br-97e2870148d4", false, false,
		`[{"dst":"100.64.0.0/10","gw":"100.64.3.1"}]`)
	got, err = parseNetworkNative([]byte(patched))
	if err != nil {
		t.Fatalf("parseNetworkNative: %v", err)
	}
	if !hasMeshRoute(got.Routes, "100.64.0.0/10", "100.64.3.1") {
		t.Errorf("hasMeshRoute = false for patched fixture, routes = %+v", got.Routes)
	}
	if hasMeshRoute(got.Routes, "100.64.0.0/10", "100.64.9.1") {
		t.Error("hasMeshRoute matched a different gateway")
	}

	if _, err := parseNetworkNative([]byte("[]")); err == nil {
		t.Error("expected error for empty results")
	}
	if _, err := parseNetworkNative([]byte("not json")); err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func TestBuildRunArgs_MeshAttach(t *testing.T) {
	spec := types.ContainerSpec{Name: "web", Image: "nginx:latest"}
	pas := []types.PortAllocation{{ContainerPort: 80, AllocatedPort: 41000, Protocol: "tcp"}}

	// Without a mesh network: no --network flag.
	off := buildRunArgs("wl-1", spec, pas, "", 0, "", nil)
	if slices.Contains(off, "--network") {
		t.Errorf("did not expect --network when mesh disabled: %v", off)
	}

	// With a mesh network: attached alongside (not instead of) the default
	// bridge network, immediately after --name so both precede image/command.
	on := buildRunArgs("wl-1", spec, pas, "", 0, "mesh0", nil)
	joinedOn := strings.Join(on, " ")
	if !strings.Contains(joinedOn, "--network bridge --network mesh0") {
		t.Fatalf("expected bridge and mesh0 both attached: %v", on)
	}
	// Mesh attach must not disturb the existing loopback port publish.
	joined := strings.Join(on, " ")
	if !strings.Contains(joined, "-p 127.0.0.1:41000:80/tcp") {
		t.Errorf("loopback port publish missing or altered: %v", on)
	}
	// Image stays last (before any command).
	if on[len(on)-1] != "nginx:latest" {
		t.Errorf("image should remain the final arg: %v", on)
	}
}

func TestBuildRunArgs_StableWithDNSAndCommand(t *testing.T) {
	spec := types.ContainerSpec{
		Name:    "api",
		Image:   "busybox",
		Command: []string{"sh", "-c", "sleep 1"},
		Env:     []string{"FOO=bar"},
	}
	args := buildRunArgs("wl-2", spec, nil, "10.0.0.1", 5353, "mesh0", nil)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run -d --name api",
		"--network bridge --network mesh0",
		"-e FOO=bar",
		"--dns 10.0.0.1 --dns-search svc.local --dns-search mesh",
		"--dns-opt port:5353",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	// Command trails the image.
	if got := args[len(args)-3:]; !slices.Equal(got, []string{"sh", "-c", "sleep 1"}) {
		t.Errorf("command should trail image, got %v", got)
	}
}
