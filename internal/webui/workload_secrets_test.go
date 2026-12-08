package webui

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestDefinitionKeepsSecretDeclarations(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	res := call(t, s, "POST", "/api/templates", `{"name":"web","kind":"container","image":"nginx",
		"secrets":[{"name":"own"},{"name":"shared","scope":"global"}],"secret_owners":{"":"1000"}}`)
	var got templateJSON
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &got) != nil {
		t.Fatalf("create: %d %s", res.Code, res.Body)
	}
	want := []serviceSecretJSON{{Name: "own", Scope: "workload"}, {Name: "shared", Scope: "global"}}
	if !reflect.DeepEqual(got.Secrets, want) || got.SecretOwners[""] != "1000" {
		t.Errorf("returned %+v", got.secretDeclJSON)
	}
	stored := s.peer.State().Templates[got.ID].Container
	if len(stored.Secrets) != 2 || stored.Secrets[1].Scope != types.SecretScopeGlobal || stored.SecretOwners[""] != "1000" {
		t.Errorf("stored %+v %v", stored.Secrets, stored.SecretOwners)
	}

	for name, body := range map[string]string{
		"bad secret name": `{"name":"api","kind":"container","image":"x","secrets":[{"name":"../x"}]}`,
		"bad identity":    `{"name":"API","kind":"container","image":"x","secrets":[{"name":"own"}]}`,
		"unknown service": `{"name":"shop","kind":"stack","compose_yaml":"services:\n  db:\n    image: x\n","secrets":[{"service":"web","name":"own"}]}`,
	} {
		if res := call(t, s, "POST", "/api/templates", body); res.Code != 400 {
			t.Errorf("%s: %d %s", name, res.Code, res.Body)
		}
	}
}

func TestListWorkloadSecretsShowsOnlyOwnNames(t *testing.T) {
	s := newTestServer(t)
	s.adminToken = "test-token"
	if err := s.peer.RecordSecrets("shop", "db", map[string]types.SecretScope{"PASS": types.SecretScopeWorkload, "shared": types.SecretScopeGlobal}); err != nil {
		t.Fatal(err)
	}
	res := call(t, s, "GET", "/api/workload-secrets/shop", "")
	if got := res.Body.String(); res.Code != 200 || got != `[{"service":"db","name":"PASS"}]`+"\n" {
		t.Errorf("%d %q", res.Code, got)
	}
}
