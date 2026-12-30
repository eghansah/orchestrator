package appfile

import (
	"reflect"
	"testing"
)

func TestEnvSecret(t *testing.T) {
	const file = `
name: shop
services:
  web:
    image: nginx
    environment: {MODE: live}
    secrets:
      - source: DB_PASSWORD
        x-orchestrator: {env: PGPASSWORD}
`
	m, _, err := Parse([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Secrets) != 1 || m.Secrets[0].Env != "PGPASSWORD" {
		t.Fatalf("secrets = %+v", m.Secrets)
	}
	out, err := Marshal(m, false)
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := Parse(out)
	if err != nil || !reflect.DeepEqual(again.Secrets, m.Secrets) {
		t.Fatalf("round trip: %v\n%s", err, out)
	}

	for name, bad := range map[string]string{
		"clashes with environment": "{source: a, x-orchestrator: {env: MODE}}",
		"invalid name":             "{source: a, x-orchestrator: {env: 1X}}",
		"with a target":            "{source: a, target: /etc/a, x-orchestrator: {env: A}}",
		"unknown setting":          "{source: a, x-orchestrator: {var: A}}",
		"compose-style as":         "{source: a, as: env}",
	} {
		_, _, err := Parse([]byte("name: s\nservices:\n  w:\n    image: nginx\n    environment: {MODE: x}\n    secrets: [" + bad + "]\n"))
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
