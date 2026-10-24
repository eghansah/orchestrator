package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
	"gopkg.in/yaml.v3"
)

func TestComposeUsesMeshGatewayDNS(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary, dataDir: dir, dnsIP: "192.0.2.1", dnsPort: 5353}
	c.SetMeshNetwork("mesh0")
	c.SetMeshDNS("100.64.1.1")
	spec := types.ComposeStackSpec{Name: "app", ComposeYAML: `services:
  web:
    image: alpine
  custom:
    image: alpine
    dns: [192.0.2.53]
    dns_search: [custom.example]
`}
	if err := c.ComposeUp(context.Background(), "wl-stack", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "stacks", "app", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	services := doc["services"].(map[string]any)
	web := services["web"].(map[string]any)
	if web["dns"].([]any)[0] != "100.64.1.1" || web["dns_search"].([]any)[0] != "svc.local" || web["dns_search"].([]any)[1] != "mesh" {
		t.Fatalf("wrong mesh DNS: %+v", web)
	}
	if _, exists := web["dns_opt"]; exists {
		t.Fatalf("custom port option injected for gateway resolver: %+v", web)
	}
	custom := services["custom"].(map[string]any)
	if custom["dns"].([]any)[0] != "192.0.2.53" || custom["dns_search"].([]any)[0] != "custom.example" {
		t.Fatalf("explicit DNS overwritten: %+v", custom)
	}
	meshNet, dnsIP, dnsPort, err := c.containerNetwork()
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(buildRunArgs("wl", types.ContainerSpec{Name: "web", Image: "alpine"}, nil, dnsIP, dnsPort, meshNet, nil), " ")
	if !strings.Contains(args, "--dns 100.64.1.1") || strings.Contains(args, "port:") {
		t.Fatalf("standalone container not using standard gateway DNS: %s", args)
	}
}

func TestFailedMeshInspectionDoesNotPublishEmptySnapshot(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "nerdctl")
	script := `#!/bin/sh
case " $* " in
  *" ps -a "*) echo '{"ID":"abc","Names":"web","Status":"Up 1 minute","Labels":"orchestrator.workload-id=wl"}' ;;
  *" inspect "*) echo 'runtime unavailable' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary}
	c.SetMeshNetwork("mesh0")
	containers, err := c.ListContainers(context.Background())
	if err == nil || containers != nil {
		t.Fatalf("inspection failure published incomplete state: containers=%+v err=%v", containers, err)
	}
}

func TestPlacementWaitsForMeshBeforeChangingRuntime(t *testing.T) {
	// No runtime binary: an early placement must reject before any stop/run.
	c := &Client{binary: "/no/runtime", dataDir: t.TempDir()}
	c.RequireMeshNetwork()
	err := c.RunContainer(context.Background(), "wl", "", types.ContainerSpec{Name: "web", Image: "alpine"}, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "mesh network is not ready") {
		t.Fatalf("early container placement: %v", err)
	}
	err = c.ComposeUp(context.Background(), "wl", types.ComposeStackSpec{Name: "app", ComposeYAML: "services: {}"}, nil, "", nil)
	if err == nil || !strings.Contains(err.Error(), "mesh network is not ready") {
		t.Fatalf("early compose placement: %v", err)
	}
	c.SetMeshDNS("100.64.1.1")
	c.SetMeshNetwork("mesh0")
	meshNet, ip, port, err := c.containerNetwork()
	if err != nil || meshNet != "mesh0" || ip != "100.64.1.1" || port != 53 {
		t.Fatalf("ready network = %q %q %d %v", meshNet, ip, port, err)
	}
}
