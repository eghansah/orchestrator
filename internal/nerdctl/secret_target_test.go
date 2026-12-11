package nerdctl

import (
	"reflect"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestSecretVolumes(t *testing.T) {
	dir := "/run/user/1000/x/out"
	tests := []struct {
		name    string
		secrets []types.ServiceSecret
		want    []string
	}{
		{"default only", []types.ServiceSecret{{Name: "a"}}, []string{dir + ":/run/secrets:ro"}},
		{"target only", []types.ServiceSecret{{Name: "k", Target: "/etc/app/key.pem"}}, []string{dir + "/k:/etc/app/key.pem:ro"}},
		{"mixed", []types.ServiceSecret{{Name: "a"}, {Name: "k", Target: "/etc/k"}}, []string{dir + ":/run/secrets:ro", dir + "/k:/etc/k:ro"}},
	}
	for _, tc := range tests {
		if got := secretVolumes(dir, tc.secrets); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestInjectStackSecretsTarget(t *testing.T) {
	in := "services:\n  web:\n    image: x\n"
	mounts := map[string]secretMount{"web": {dir: "/d/out", names: "k", volumes: secretVolumes("/d/out", []types.ServiceSecret{{Name: "k", Target: "/etc/k"}})}}
	out, err := injectStackSecrets(in, "h", mounts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "/d/out/k:/etc/k:ro") || strings.Contains(out, "/run/secrets") {
		t.Errorf("unexpected compose:\n%s", out)
	}
}
