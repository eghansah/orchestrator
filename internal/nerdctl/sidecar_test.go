package nerdctl

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

var testNet = PrivateNetwork{Slot: 1, Subnet: netip.MustParsePrefix("10.231.2.0/23")}

func TestProxyConflist(t *testing.T) {
	raw := `{"cniVersion":"1.0.0","name":"omtls-1","nerdctlID":"x","plugins":[{"type":"bridge","bridge":"br-1","ipMasq":true,"ipam":{"type":"host-local"}},{"type":"portmap"},{"type":"firewall"}]}`
	out, err := proxyConflist([]byte(raw), testNet)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Name    string           `json:"name"`
		ID      string           `json:"nerdctlID"`
		Plugins []map[string]any `json:"plugins"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "omtls-1-px" || doc.ID == "x" || len(doc.Plugins) != 2 {
		t.Fatalf("%s", out)
	}
	bridge, tuning := doc.Plugins[0], doc.Plugins[1]
	// Masquerade rules per address make a start take over a minute.
	if bridge["bridge"] != "br-1" || bridge["ipMasq"] != false {
		t.Fatalf("bridge %v", bridge["ipMasq"])
	}
	addresses := bridge["ipam"].(map[string]any)["addresses"].([]any)
	if len(addresses) != 1+testNet.VIPs() || addresses[0].(map[string]any)["address"] != "10.231.2.3/23" {
		t.Fatalf("%d addresses", len(addresses))
	}
	if tuning["type"] != "tuning" || tuning["mac"] != "02:00:0a:e7:02:03" {
		t.Fatalf("tuning %v", tuning)
	}
}

func TestProtectedApplicationRunArgs(t *testing.T) {
	spec := types.ContainerSpec{Name: "a", Image: "img", Ports: []types.PortMapping{{ContainerPort: 9000}}, Command: []string{"serve"}}
	args := attachedRunArgs("w1", spec, Attachment{Network: "omtls-1", IP: "10.231.2.2", DNS: "10.231.2.3", MAC: testNet.MAC(testNet.AppIP())}, nil)
	joined := strings.Join(args, " ")
	for _, want := range []string{"--network omtls-1", "--ip 10.231.2.2", "--mac-address 02:00:0a:e7:02:02", "--dns 10.231.2.3"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	// Nothing may reach the application except through its proxy.
	if slices.Contains(args, "-p") || slices.Contains(args, "--publish") {
		t.Errorf("a protected application publishes a port: %s", joined)
	}
	if strings.Count(joined, "--network") != 1 || !strings.HasSuffix(joined, "img serve") {
		t.Errorf("args: %s", joined)
	}
}

func TestSoleNameserver(t *testing.T) {
	got, changed := soleNameserver("search svc.local mesh\nnameserver 10.0.2.1\nnameserver 10.231.2.3\n", "10.231.2.3")
	if !changed || got != "search svc.local mesh\nnameserver 10.231.2.3\n" {
		t.Fatalf("%q %v", got, changed)
	}
	if _, changed := soleNameserver(got, "10.231.2.3"); changed {
		t.Fatal("rewritten again")
	}
}
