package webui

import (
	"encoding/json"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestTemplateDeployUpdatesReplicatedParentInPlace(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	old := types.Workload{ID: "web-id", Kind: types.KindContainer, Phase: types.PhaseRunning,
		Container: &types.ContainerSpec{Name: "web", Image: "nginx:v1", Replicas: 2}}
	if err := s.peer.ApplyWorkload(old); err != nil {
		t.Fatal(err)
	}

	created := call(t, s, "POST", "/api/templates", `{"name":"web","kind":"container","image":"nginx:v2","replicas":2}`)
	if created.Code != 200 {
		t.Fatalf("create template: %d %s", created.Code, created.Body)
	}
	var template templateJSON
	if err := json.Unmarshal(created.Body.Bytes(), &template); err != nil || template.Replicas != 2 {
		t.Fatalf("template = %+v, %v", template, err)
	}

	deployed := call(t, s, "POST", "/api/templates/"+template.ID+"/deploy", "")
	if deployed.Code != 200 {
		t.Fatalf("deploy template: %d %s", deployed.Code, deployed.Body)
	}
	state := s.peer.State()
	if len(state.Workloads) != 1 || state.Workloads[old.ID].Container.Image != "nginx:v2" || state.Workloads[old.ID].Phase != types.PhasePending {
		t.Fatalf("rolling deploy changed workload identity or spec: %+v", state.Workloads)
	}
}
