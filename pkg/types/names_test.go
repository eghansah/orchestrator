package types

import "testing"

func TestValidateStoredName(t *testing.T) {
	for _, ok := range []string{"db-pass", "DB_PASSWORD", "app.conf", "_x"} {
		if err := ValidateStoredName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "a/b", ".env", "-x", "a b", "a?b", "a\nb"} {
		if ValidateStoredName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateSecretPath(t *testing.T) {
	for _, ok := range []string{"orchestrator/db-pass", "orchestrator/old name", "orchestrator/team/db"} {
		if err := ValidateSecretPath(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "orchestrator/", "other/x", "orchestrator-workloads/x",
		"orchestrator/../sys/x", "orchestrator/a//b", "orchestrator/a?b", "orchestrator/%2e%2e/x"} {
		if ValidateSecretPath(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
