package nerdctl

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
	"gopkg.in/yaml.v3"
)

func TestComposeUpLabelsEveryServiceWithWorkloadID(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary, dataDir: dir}
	spec := types.ComposeStackSpec{Name: "shop", ComposeYAML: `services:
  api:
    image: alpine
    labels: {team: shop}
  db:
    image: alpine
    labels: ["orchestrator.workload-id=forged", "tier=data"]
  worker:
    image: alpine
`}
	if err := c.ComposeUp(context.Background(), "wl-shop", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "stacks", "shop", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Labels any `yaml:"labels"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for name, svc := range doc.Services {
		found := 0
		switch l := svc.Labels.(type) {
		case map[string]any:
			if l[workloadIDLabel] == "wl-shop" && l["team"] == "shop" {
				found = 1
			}
		case []any:
			for _, e := range l {
				if e == workloadIDLabel+"=wl-shop" {
					found++
				}
				if e == workloadIDLabel+"=forged" {
					t.Fatalf("%s kept a user-supplied workload id: %v", name, l)
				}
			}
		}
		if found != 1 {
			t.Fatalf("service %s labels = %#v, want exactly one workload id label", name, svc.Labels)
		}
	}
}

func TestListContainersReadsInspectedComposeIdentity(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "nerdctl")
	script := `#!/bin/sh
case " $* " in
  *" ps -a "*)
    echo '{"ID":"aaa","Names":"shop-api-1","Status":"Up 1 minute","Labels":"com.docker.compose.project=shop"}'
    echo '{"ID":"bbb","Names":"web","Status":"Up 1 minute","Labels":"orchestrator.workload-id=wl-web"}'
    echo '{"ID":"ccc","Names":"old","Status":"Exited (0)","Labels":"com.docker.compose.project=shop,com.docker.compose.service=api,com.docker.compose.container-number=2"}' ;;
  *" inspect "*) cat <<'JSON'
[{"Id":"aaa111","Name":"shop-api-1","Config":{"Labels":{"orchestrator.workload-id":"wl-shop","com.docker.compose.project":"shop","com.docker.compose.service":"api","com.docker.compose.container-number":"1"}},"NetworkSettings":{"Networks":{"mesh0":{"IPAddress":"100.64.1.10"}}}},
 {"Id":"bbb222","Name":"web","Config":{"Labels":{"orchestrator.workload-id":"wl-web"}},"NetworkSettings":{"Networks":{"mesh0":{"IPAddress":"100.64.1.2"},"bridge":{"IPAddress":"10.4.0.2"}}}}]
JSON
  ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary}
	c.SetMeshNetwork("mesh0")
	got, err := c.ListContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []types.ActualContainer{
		{WorkloadID: "wl-shop", ContainerID: "aaa", Name: "shop-api-1", Status: "Up 1 minute", MeshIP: "100.64.1.10", ComposeProject: "shop", ComposeService: "api", ComposeNumber: 1, State: types.StateRunning},
		{WorkloadID: "wl-web", ContainerID: "bbb", Name: "web", Status: "Up 1 minute", MeshIP: "100.64.1.2", State: types.StateRunning},
		{ContainerID: "ccc", Name: "old", Status: "Exited (0)", ComposeProject: "shop", ComposeService: "api", ComposeNumber: 2, State: types.StateExited},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

func TestRemoveByWorkloadIDLeavesStackServices(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	log := filepath.Join(dir, "log")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
case " $* " in
  *" ps -a "*)
    echo '{"ID":"aaa","Names":"shop-api-1","Status":"Up","Labels":"orchestrator.workload-id=wl-shop,com.docker.compose.project=shop"}' ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary, dataDir: dir}
	if err := c.RemoveContainerByWorkloadID(context.Background(), "wl-shop", ""); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	if strings.Count(string(data), "\n") != 1 || !strings.Contains(string(data), "ps -a") {
		t.Fatalf("stack service treated as a standalone container: %q", data)
	}
}

// Fixture shape from a real nerdctl v2.3.1 container attached to bridge and
// an internal mesh network: interfaces, not network names, key the map.
func TestNetworkIPMapsInterfaceOrderFromLabel(t *testing.T) {
	raw := `[{"Id":"09bc96fb9050","Name":"probe","Config":{"Labels":{"nerdctl/networks":"[\"bridge\",\"mesh0\"]"}},
	  "NetworkSettings":{"Networks":{"unknown-eth0":{"IPAddress":"10.4.0.66"},"unknown-eth1":{"IPAddress":"100.64.1.2"}}}}]`
	var results []ContainerInspectResult
	if err := json.Unmarshal([]byte(raw), &results); err != nil {
		t.Fatal(err)
	}
	if got := networkIP(results[0], "mesh0"); got != "100.64.1.2" {
		t.Fatalf("mesh0 IP = %q", got)
	}
	if got := networkIP(results[0], "bridge"); got != "10.4.0.66" {
		t.Fatalf("bridge IP = %q", got)
	}
	if got := networkIP(results[0], "other"); got != "" {
		t.Fatalf("unattached network IP = %q", got)
	}
	// A runtime that keys by network name still works.
	results[0].NetworkSettings.Networks = map[string]struct {
		IPAddress  string `json:"IPAddress"`
		Gateway    string `json:"Gateway"`
		MacAddress string `json:"MacAddress"`
	}{"mesh0": {IPAddress: "100.64.1.9"}}
	if got := networkIP(results[0], "mesh0"); got != "100.64.1.9" {
		t.Fatalf("name-keyed IP = %q", got)
	}
}

func TestNetworkNameMapsInterfaceKeys(t *testing.T) {
	var r ContainerInspectResult
	r.Config.Labels = map[string]string{networksLabel: `["bridge","mesh0"]`}
	for key, want := range map[string][2]string{
		"unknown-eth0": {"bridge", "eth0"},
		"unknown-eth1": {"mesh0", "eth1"},
		"unknown-eth5": {"unknown-eth5", "eth5"}, // beyond the label: keep the raw key
		"mesh0":        {"mesh0", ""},            // already a network name
	} {
		if net, iface := r.NetworkName(key); net != want[0] || iface != want[1] {
			t.Errorf("%s -> (%q, %q), want %v", key, net, iface, want)
		}
	}
	r.Config.Labels = nil // no label: nothing to map from
	if net, iface := r.NetworkName("unknown-eth0"); net != "unknown-eth0" || iface != "eth0" {
		t.Errorf("without label: (%q, %q)", net, iface)
	}
}
