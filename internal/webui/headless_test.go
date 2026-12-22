package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/agent"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/observed"
	"github.com/eghansah/orchestrator/pkg/export"
	"github.com/eghansah/orchestrator/pkg/types"
)

func call(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

func TestHeadlessServiceAPI(t *testing.T) {
	s := newTestServer(t)
	s.agent = agent.New(nil, agent.Config{NodeID: "n1"})
	s.adminToken = "test-token"
	resp, err := s.ctrl.SubmitStack(context.Background(), &gen.SubmitStackRequest{Spec: &gen.ComposeStackSpec{
		Name: "shop", ComposeYaml: "services:\n  api:\n    image: alpine\n  db:\n    image: alpine\n"}})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit stack: %v %v", resp, err)
	}
	stackID := resp.WorkloadId
	subnet := s.peer.State().Nodes["n1"].MeshSubnet
	ip := strings.TrimSuffix(subnet, "0/24") + "20"
	api := types.ActualContainer{WorkloadID: stackID, ContainerID: "c1", Name: "shop-api-1", Status: "Up",
		MeshIP: ip, ComposeProject: "shop", ComposeService: "api", ComposeNumber: 1}
	reports := observed.NewStore()
	reports.Record(types.ActualWorkloadState{NodeID: "n1", ReportedAt: time.Now(), Containers: []types.ActualContainer{api}})
	s.ctrl.SetActualStates(reports.AllStates)

	var targets []headlessWorkloadJSON
	if w := call(t, s, "GET", "/api/headless-services/targets", ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &targets) != nil ||
		len(targets) != 1 || strings.Join(targets[0].ComposeServices, ",") != "api,db" {
		t.Fatalf("targets: %d %s", w.Code, w.Body)
	}

	body := `{"name":"shop-api","container_port":8080,"target":{"workload_kind":"stack","workload_name":"shop","selection":"replica","compose_service":"api","ordinal":1}}`
	if w := call(t, s, "POST", "/api/headless-services/preview", body); !strings.Contains(w.Body.String(), ip) || !strings.Contains(w.Body.String(), "shop-api.mesh:8080") {
		t.Fatalf("preview: %s", w.Body)
	}
	if w := call(t, s, "POST", "/api/headless-services", body); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := call(t, s, "POST", "/api/headless-services", body); w.Code != http.StatusConflict {
		t.Fatalf("duplicate create: %d %s", w.Code, w.Body)
	}
	// db has no instance: saved, but unavailable.
	dbBody := strings.Replace(strings.Replace(body, `"shop-api"`, `"shop-db"`, 1), `"compose_service":"api","ordinal":1`, `"compose_service":"db","ordinal":1`, 1)
	if w := call(t, s, "POST", "/api/headless-services", dbBody); w.Code != 200 {
		t.Fatalf("create db alias: %d %s", w.Code, w.Body)
	}

	var list []headlessServiceJSON
	if w := call(t, s, "GET", "/api/headless-services", ""); json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 2 {
		t.Fatalf("list: %s", w.Body)
	}
	if list[0].Name != "shop-api" || list[0].Status != "available" || len(list[0].Endpoints) != 1 || list[0].Endpoints[0].IP != ip ||
		list[0].DNSName != "shop-api.mesh" || list[0].TargetLabel != "shop / api #1" {
		t.Fatalf("api alias: %+v", list[0])
	}
	if list[1].Status != "unavailable" || list[1].Reason == "" || len(list[1].Endpoints) != 0 {
		t.Fatalf("db alias: %+v", list[1])
	}

	// Export, delete, import: identity resolves to the workload again.
	bundle := export.FromState(s.peer.State())
	if len(bundle.HeadlessServices) != 2 {
		t.Fatalf("exported %+v", bundle.HeadlessServices)
	}
	for _, hs := range list {
		if w := call(t, s, "POST", "/api/headless-services/"+hs.ID+"/delete", ""); w.Code != 200 {
			t.Fatalf("delete: %d %s", w.Code, w.Body)
		}
	}
	if _, ok := s.peer.State().Workloads[stackID]; !ok {
		t.Fatal("delete removed the target workload")
	}
	data, _ := bundle.Marshal()
	parsed, err := export.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	report := s.applyBundle(context.Background(), &export.Bundle{HeadlessServices: parsed.HeadlessServices}, false)
	if report.Imported["headless_services"] != 2 || len(report.Errors) != 0 {
		t.Fatalf("import: %+v", report)
	}
	for _, hs := range s.peer.State().HeadlessServices {
		if hs.Target.WorkloadKind != types.KindStack || hs.Target.WorkloadName != "shop" || hs.Target.WorkloadID != "" {
			t.Fatalf("imported target %+v", hs.Target)
		}
	}
}

// A client sending only workload_id (e.g. a console tab opened before name
// binding) gets the same answer from preview as from save.
func TestHeadlessPreviewAcceptsIDOnlyTarget(t *testing.T) {
	s := newTestServer(t)
	s.agent = agent.New(nil, agent.Config{NodeID: "n1"})
	s.adminToken = "test-token"
	resp, err := s.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{Name: "web", Image: "alpine"}})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	body := `{"name":"web-alias","container_port":80,"target":{"workload_id":"` + resp.WorkloadId + `","selection":"group"}}`
	w := call(t, s, "POST", "/api/headless-services/preview", body)
	var preview struct {
		Error      string             `json:"error"`
		Resolution headlessResolution `json:"resolution"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || preview.Error != "" || preview.Resolution.TargetLabel != "web" {
		t.Fatalf("preview: %s", w.Body)
	}
	if w := call(t, s, "POST", "/api/headless-services", body); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	for _, hs := range s.peer.State().HeadlessServices {
		if hs.Target.WorkloadName != "web" || hs.Target.WorkloadID != "" {
			t.Fatalf("saved target %+v", hs.Target)
		}
	}
}
