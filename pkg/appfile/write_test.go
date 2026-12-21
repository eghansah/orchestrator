package appfile

import (
	"reflect"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestMarshalReadsBack(t *testing.T) {
	want := types.AppManifest{
		Name: "shop", Image: "ghcr.io/me/shop@sha256:abc", Port: 8080, Replicas: 2,
		Health: "/healthz", Domain: "shop.example.com",
		Env: map[string]string{"PRICE": "$5", "ON": "true", "N": "007", "EMPTY": "", "PEM": "a\nb: #c"},
		Secrets: []types.ServiceSecret{
			{Name: "SESSION_KEY"},
			{Name: "DB_PASSWORD", Scope: types.SecretScopeGlobal, Global: "shared-db"},
			{Name: "API", Scope: types.SecretScopeGlobal},
			{Name: "tls.key", Target: "/etc/app/tls.key"},
		},
	}
	data, err := Marshal(want, false)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := Parse(data)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v\n%s", got, want, data)
	}
}

func TestMarshalHidesEnvironmentValues(t *testing.T) {
	data, err := Marshal(types.AppManifest{Name: "shop", Image: "nginx", Env: map[string]string{"TOKEN": "hunter2"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hunter2") || !strings.Contains(string(data), "${TOKEN}") {
		t.Fatalf("%s", data)
	}
	if _, _, err := Parse(data); err == nil {
		t.Fatal("a file with placeholders can be deployed")
	}
}
