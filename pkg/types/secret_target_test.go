package types

import "testing"

func TestSecretTargetValidation(t *testing.T) {
	for target, ok := range map[string]bool{
		"": true, "/etc/app/key.pem": true,
		"relative/x": false, "/etc/../x": false, "/": false,
		"/run/secrets/x": false, "/run/secrets": false, "/a:b": false,
	} {
		w := Workload{Container: &ContainerSpec{Name: "api", Secrets: []ServiceSecret{{Name: "k", Target: target}}}}
		if err := ValidateWorkloadSecrets(w); (err == nil) != ok {
			t.Errorf("target %q: err = %v, want ok=%v", target, err, ok)
		}
	}
}

func TestGlobalSecretAlias(t *testing.T) {
	tests := []struct {
		name   string
		secret ServiceSecret
		ok     bool
	}{
		{"global alias", ServiceSecret{Name: "DB_PASS", Global: "prod/db password", Scope: SecretScopeGlobal}, true},
		{"workload alias", ServiceSecret{Name: "DB_PASS", Global: "other"}, false},
		{"unsafe file name", ServiceSecret{Name: "../x", Global: "db", Scope: SecretScopeGlobal}, false},
	}
	for _, tc := range tests {
		w := Workload{Container: &ContainerSpec{Name: "app", Secrets: []ServiceSecret{tc.secret}}}
		if err := ValidateWorkloadSecrets(w); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
