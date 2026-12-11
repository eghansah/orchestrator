package webui

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func TestEditingADefinitionKeepsSettingsTheFormLacks(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	res := call(t, s, "POST", "/api/templates", `{"name":"web","kind":"container","image":"nginx",
		"command":["sleep","1"],"env":["A=1"],"ports":[{"container_port":80,"protocol":"tcp"}],
		"labels":{"team":"a"},"namespace":"other","restart_policy":"never","relocatable":true}`)
	var created templateJSON
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &created) != nil {
		t.Fatalf("create: %d %s", res.Code, res.Body)
	}
	before := *s.peer.State().Templates[created.ID].Container

	update := func(body string) {
		t.Helper()
		if res := call(t, s, "POST", "/api/templates/"+created.ID+"/update", body); res.Code != 200 {
			t.Fatalf("update: %d %s", res.Code, res.Body)
		}
	}
	// What the console sends.
	update(`{"name":"web","kind":"container","image":"nginx:2","replicas":1}`)
	after := *s.peer.State().Templates[created.ID].Container
	before.Image = "nginx:2"
	if !reflect.DeepEqual(after, before) {
		t.Errorf("settings lost:\n got %+v\nwant %+v", after, before)
	}
	// A client that does send them can still clear them.
	update(`{"name":"web","kind":"container","image":"nginx","env":[],"labels":{},"relocatable":false}`)
	after = *s.peer.State().Templates[created.ID].Container
	if len(after.Env) != 0 || len(after.Labels) != 0 || after.Relocatable || len(after.Command) != 2 {
		t.Errorf("after clearing: %+v", after)
	}
}

func TestSaveAsDefinitionCopiesTheWholeSpec(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	if res := call(t, s, "POST", "/api/config-values", `{"name":"b","value":"resolved"}`); res.Code != 200 {
		t.Fatalf("config value: %d %s", res.Code, res.Body)
	}
	spec := &gen.ContainerSpec{Name: "web", Image: "nginx", Command: []string{"sleep", "1"}, RestartPolicy: "never",
		Relocatable: true, ConfigRefs: map[string]string{"A": "b"},
		Volumes: []*gen.VolumeMount{{Type: "config", Source: "b", Mode: 0o440}}}
	resp, err := s.ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: spec})
	if err != nil || !resp.Accepted {
		t.Fatalf("submit: %v %v", resp, err)
	}
	res := call(t, s, "POST", "/api/workloads/"+resp.WorkloadId+"/save-definition", `{"description":"d"}`)
	var got templateJSON
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &got) != nil {
		t.Fatalf("save: %d %s", res.Code, res.Body)
	}
	want := *s.peer.State().Workloads[resp.WorkloadId].Container
	want.Name = ""
	if saved := *s.peer.State().Templates[got.ID].Container; got.Name != "web" || !reflect.DeepEqual(saved, want) {
		t.Errorf("saved %q %+v, want %+v", got.Name, saved, want)
	} else if len(saved.Env) != 0 {
		t.Errorf("a resolved value was saved: %v", saved.Env)
	}
}
