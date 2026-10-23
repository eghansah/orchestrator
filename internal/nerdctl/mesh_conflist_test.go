package nerdctl

import (
	"encoding/json"
	"slices"
	"testing"
)

// meshConflistFixture mirrors the conflist nerdctl v2.3.1 writes for a
// `network create --internal` mesh network (captured locally): no portmap
// plugin, no ipam routes, nerdctl's own bookkeeping fields present.
const meshConflistFixture = `{
  "cniVersion": "1.0.0",
  "name": "mesh0",
  "nerdctlID": "9d1e849a1cbf3b7bd6f8e1a2c3d4e5f60718293a4b5c6d7e8f901234567890ab",
  "nerdctlLabels": {
    "orchestrator.mesh": "100.64.3.0/24"
  },
  "plugins": [
    {
      "type": "bridge",
      "bridge": "br-97e2870148d4",
      "isGateway": false,
      "ipMasq": false,
      "hairpinMode": true,
      "mtu": 1380,
      "ipam": {
        "ranges": [
          [
            {
              "gateway": "100.64.3.1",
              "subnet": "100.64.3.0/24"
            }
          ]
        ],
        "type": "host-local"
      }
    },
    {
      "type": "firewall",
      "backend": "iptables",
      "ingressPolicy": "same-bridge"
    },
    {
      "type": "tuning"
    }
  ]
}`

func TestInjectMeshRoute(t *testing.T) {
	patched, changed, err := injectMeshRoute([]byte(meshConflistFixture), "100.64.0.0/10", "100.64.3.1")
	if err != nil {
		t.Fatalf("injectMeshRoute: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true on first injection")
	}

	var doc map[string]any
	if err := json.Unmarshal(patched, &doc); err != nil {
		t.Fatalf("patched conflist is not valid JSON: %v", err)
	}

	// nerdctl's bookkeeping and the other plugins must survive untouched.
	if doc["nerdctlID"] != "9d1e849a1cbf3b7bd6f8e1a2c3d4e5f60718293a4b5c6d7e8f901234567890ab" {
		t.Errorf("nerdctlID altered: %v", doc["nerdctlID"])
	}
	labels, _ := doc["nerdctlLabels"].(map[string]any)
	if labels["orchestrator.mesh"] != "100.64.3.0/24" {
		t.Errorf("nerdctlLabels altered: %v", doc["nerdctlLabels"])
	}
	plugins, _ := doc["plugins"].([]any)
	if len(plugins) != 3 {
		t.Fatalf("plugin count changed: %d, want 3", len(plugins))
	}
	bridge, _ := plugins[0].(map[string]any)
	if bridge["mtu"] != float64(1380) {
		t.Errorf("bridge mtu altered: %v", bridge["mtu"])
	}
	ipam, _ := bridge["ipam"].(map[string]any)
	routes, _ := ipam["routes"].([]any)
	if len(routes) != 1 {
		t.Fatalf("ipam routes = %v, want exactly the injected one", routes)
	}
	route, _ := routes[0].(map[string]any)
	if route["dst"] != "100.64.0.0/10" || route["gw"] != "100.64.3.1" {
		t.Errorf("injected route = %v", route)
	}
	if ranges, _ := ipam["ranges"].([]any); len(ranges) != 1 {
		t.Errorf("ipam ranges altered: %v", ipam["ranges"])
	}

	// Second injection on the already-patched document is a no-op.
	again, changed, err := injectMeshRoute(patched, "100.64.0.0/10", "100.64.3.1")
	if err != nil {
		t.Fatalf("second injectMeshRoute: %v", err)
	}
	if changed {
		t.Error("expected changed=false when route already present")
	}
	if string(again) != string(patched) {
		t.Error("no-op injection altered the document")
	}
}

func TestInjectMeshRoute_Errors(t *testing.T) {
	if _, _, err := injectMeshRoute([]byte("not json"), "100.64.0.0/10", "100.64.3.1"); err == nil {
		t.Error("expected error for invalid JSON")
	}
	if _, _, err := injectMeshRoute([]byte(`{"plugins":[{"type":"firewall"}]}`), "100.64.0.0/10", "100.64.3.1"); err == nil {
		t.Error("expected error when no bridge plugin present")
	}
	if _, _, err := injectMeshRoute([]byte(`{"plugins":[{"type":"bridge"}]}`), "100.64.0.0/10", "100.64.3.1"); err == nil {
		t.Error("expected error when bridge plugin has no ipam")
	}
	if _, _, err := injectMeshRoute([]byte(`{"name":"mesh0"}`), "100.64.0.0/10", "100.64.3.1"); err == nil {
		t.Error("expected error when plugins list is missing")
	}
}

// inspectFixture builds the minimal ContainerInspectResult classifyMeshAttachments
// consumes: name, labels, and (optionally) a runtime networks map.
func inspectFixture(name string, labels map[string]string, runtimeNets ...string) ContainerInspectResult {
	var r ContainerInspectResult
	r.Name = name
	r.Config.Labels = labels
	if len(runtimeNets) > 0 {
		r.NetworkSettings.Networks = make(map[string]struct {
			IPAddress  string `json:"IPAddress"`
			Gateway    string `json:"Gateway"`
			MacAddress string `json:"MacAddress"`
		}, len(runtimeNets))
		for _, n := range runtimeNets {
			r.NetworkSettings.Networks[n] = struct {
				IPAddress  string `json:"IPAddress"`
				Gateway    string `json:"Gateway"`
				MacAddress string `json:"MacAddress"`
			}{}
		}
	}
	return r
}

func TestClassifyMeshAttachments(t *testing.T) {
	results := []ContainerInspectResult{
		// Managed single container, stopped (networks label only) — evicted.
		inspectFixture("web", map[string]string{
			workloadIDLabel: "wl-1",
			networksLabel:   `["bridge","mesh0"]`,
		}),
		// Compose service — evicted, project remembered.
		inspectFixture("shop-db-1", map[string]string{
			ComposeProjectLabel: "shop",
			networksLabel:       `["shop_default","mesh0"]`,
		}),
		// Second service of the same project — project deduped.
		inspectFixture("shop-api-1", map[string]string{
			ComposeProjectLabel: "shop",
			networksLabel:       `["shop_default","mesh0"]`,
		}),
		// Managed single on bridge only — not attached, ignored.
		inspectFixture("worker", map[string]string{
			workloadIDLabel: "wl-2",
			networksLabel:   `["bridge"]`,
		}),
		// Unmanaged container on mesh0 — reported, never removed.
		inspectFixture("manual", map[string]string{
			networksLabel: `["mesh0"]`,
		}),
		// No networks label; runtime NetworkSettings fallback identifies it.
		inspectFixture("legacy", map[string]string{
			workloadIDLabel: "wl-3",
		}, "bridge", "mesh0"),
		// Compose service that also carries its stack's workload ID — still
		// re-upped as a project, never treated as a standalone placement.
		inspectFixture("shop-web-1", map[string]string{
			ComposeProjectLabel: "shop",
			workloadIDLabel:     "wl-shop",
			networksLabel:       `["mesh0"]`,
		}),
		// Labeled system service, and a pre-label one identified by its
		// recorded container ID — never by name alone.
		withID(inspectFixture("ingressd", map[string]string{SystemServiceLabel: "ingressd", networksLabel: `["bridge","mesh0"]`}), "aaa"),
		withID(inspectFixture("router", map[string]string{networksLabel: `["mesh0"]`}), "bbb111"),
		withID(inspectFixture("ingressd-copy", map[string]string{networksLabel: `["mesh0"]`}), "ccc"),
		// Docker-style leading slash in the name is stripped.
		inspectFixture("/slashed", map[string]string{
			workloadIDLabel: "wl-4",
			networksLabel:   `["mesh0"]`,
		}),
	}

	ev := classifyMeshAttachments(results, "mesh0", map[string]string{"bbb": "meshrouterd"})
	wantRemove := []string{"web", "shop-db-1", "shop-api-1", "legacy", "shop-web-1", "slashed"}
	if !slices.Equal(ev.Remove, wantRemove) {
		t.Errorf("Remove = %v, want %v", ev.Remove, wantRemove)
	}
	if !slices.Equal(ev.Projects, []string{"shop"}) {
		t.Errorf("Projects = %v, want [shop]", ev.Projects)
	}
	if !slices.Equal(ev.Unmanaged, []string{"ingressd-copy", "manual"}) {
		t.Errorf("Unmanaged = %v, want [ingressd-copy manual]", ev.Unmanaged)
	}
	if !slices.Equal(ev.System, []string{"ingressd", "meshrouterd"}) {
		t.Errorf("System = %v, want [ingressd meshrouterd]", ev.System)
	}

	// Nothing attached: everything empty.
	empty := classifyMeshAttachments(results, "othernet", nil)
	if len(empty.Remove) != 0 || len(empty.Projects) != 0 || len(empty.Unmanaged) != 0 {
		t.Errorf("expected empty evictions for unrelated network, got %+v", empty)
	}
}

func withID(r ContainerInspectResult, id string) ContainerInspectResult {
	r.ID = id
	return r
}
