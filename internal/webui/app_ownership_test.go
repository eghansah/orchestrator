package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

// appState gives the server a deployed app: record, workload, domain and rule.
func appState(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	node := s.peer.State().Nodes["n1"]
	node.ProtocolVersion = types.ProtocolVersion
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.peer.RegisterNode(node))
	digest := "img@sha256:" + strings.Repeat("a", 64)
	_, err := s.peer.CreateRelease("shop", types.Release{Image: digest,
		Manifest: types.AppManifest{Name: "shop", Image: "img:1", Port: 80, Domain: "shop.example.com"}})
	must(err)
	must(s.peer.UpdateRelease("shop", 1, types.ReleasePending, types.ReleaseDeploying, "", node.LastSeenAt))
	must(s.peer.UpdateRelease("shop", 1, types.ReleaseDeploying, types.ReleaseLive, "", node.LastSeenAt))
	_, err = s.peer.CreateWorkload(types.Workload{ID: "app-shop", Kind: types.KindContainer, NodeID: "n1", Phase: types.PhaseRunning,
		Container: &types.ContainerSpec{Name: "shop", Image: digest, Ports: []types.PortMapping{{ContainerPort: 80}}}})
	must(err)
	must(s.peer.ApplyDomain(types.Domain{ID: "d1", Name: "shop.example.com", Enabled: true}))
	must(s.peer.ApplyIngress(types.IngressRule{ID: "app-shop", DomainID: "d1", Host: "shop.example.com", ContainerFQDN: "shop", ContainerPort: 80}))
	must(s.peer.ApplyTemplate(types.WorkloadTemplate{ID: "t1", Name: "shop", Kind: types.KindContainer,
		Container: &types.ContainerSpec{Name: "shop", Image: "mine"}}))
	return s
}

func TestWebRefusesToEditAnAppsObjects(t *testing.T) {
	s := appState(t)
	const rule = `{"domain_id":"d1","container_fqdn":"shop","container_port":80}`
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		id      string
		body    string
	}{
		"delete workload": {s.handleRemove, "app-shop", ""},
		"deploy template": {s.handleDeployTemplate, "t1", ""},
		"delete ingress":  {s.handleDeleteIngress, "app-shop", ""},
		"update ingress":  {s.handleUpdateIngress, "app-shop", rule},
		"new ingress":     {s.handleCreateIngress, "", rule},
		"delete domain":   {s.handleDeleteDomain, "d1", ""},
		"disable domain":  {s.handleToggleDomain, "d1", ""},
		"rename domain":   {s.handleUpdateDomain, "d1", `{"name":"other.example.com"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		req.SetPathValue("id", tc.id)
		w := httptest.NewRecorder()
		tc.handler(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "belongs to app") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	state := s.peer.State()
	if state.Workloads["app-shop"].Container == nil || state.IngressRules["app-shop"].ContainerFQDN != "shop" ||
		len(state.IngressRules) != 1 || state.Domains["d1"].Name != "shop.example.com" || !state.Domains["d1"].Enabled {
		t.Fatal("something changed")
	}
}

func TestExportCarriesAppsNotTheirObjects(t *testing.T) {
	bundle := export.FromState(appState(t).peer.State())
	if len(bundle.Workloads) != 0 || len(bundle.IngressRules) != 0 || len(bundle.Domains) != 1 || len(bundle.Apps) != 1 {
		t.Fatalf("workloads %d, rules %d, apps %d", len(bundle.Workloads), len(bundle.IngressRules), len(bundle.Apps))
	}
	data, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	read, err := export.Unmarshal(data)
	if err != nil || read.Apps[0].Manifest.Domain != "shop.example.com" || !strings.HasPrefix(read.Apps[0].Image, "img@sha256:") {
		t.Fatalf("%+v %v", read.Apps, err)
	}

	// Into an empty cluster: the app is deployed afresh, by digest.
	to := newTestServer(t)
	node := to.peer.State().Nodes["n1"]
	node.ProtocolVersion = types.ProtocolVersion
	if err := to.peer.RegisterNode(node); err != nil {
		t.Fatal(err)
	}
	report := to.applyBundle(context.Background(), read, false)
	app := to.peer.State().Apps["shop"]
	if len(report.Errors) != 0 || report.Imported["apps"] != 1 || len(app.Releases) != 1 || app.Releases[0].Image != read.Apps[0].Image {
		t.Fatalf("%+v %+v", report, app.Releases)
	}
}
