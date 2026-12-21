package appfile

import (
	"slices"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestParse(t *testing.T) {
	m, notices, err := Parse([]byte(`
version: "3.9"
name: shop
x-common: &c {A: "1"}
services:
  web:
    image: ghcr.io/me/shop:1
    expose: [8080]
    ports: ["9000:8080"]
    environment: {LOG: info, PRICE: "5$$", N: 3}
    deploy: {replicas: 2}
    x-orchestrator: {health: /healthz}
    restart: unless-stopped
`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "shop" || m.Image != "ghcr.io/me/shop:1" || m.Port != 8080 || m.Replicas != 2 || m.Health != "/healthz" ||
		m.Env["PRICE"] != "5$" || m.Env["N"] != "3" || len(notices) != 2 {
		t.Fatalf("%+v %v", m, notices)
	}
	m, _, err = Parse([]byte("name: a\nservices: {w: {image: i, environment: [K=v=w, E=]}}"))
	if err != nil || m.Env["K"] != "v=w" || m.Env["E"] != "" || m.Replicas != 1 || m.Port != 0 {
		t.Fatalf("%+v %v", m, err)
	}
}

// Anything unsupported must be named, never dropped.
func TestParseRefuses(t *testing.T) {
	service := func(line string) string { return "name: a\nservices:\n  w:\n    image: i\n    " + line }
	for file, want := range map[string]string{
		service("privileged: true"):                          "privileged",
		service("volumes: [/:/host]"):                        "volumes",
		service("build: ."):                                  "build",
		service("command: sh"):                               "command",
		service("x-orchestrator: {domain: d}"):               "needs a port",
		service("x-orchestrator: {databases: []}"):           "databases",
		service("deploy: {resources: {}}"):                   "resources",
		service("environment: [HOME]"):                       "needs a value",
		service("environment: {A: '${B}'}"):                  "variables",
		service("ports: ['80', '81']"):                       "one port",
		service("ports: ['53/udp']"):                         "udp",
		service("ports: [{target: 80}]"):                     "short form",
		service("restart: \"no\""):                           "restart",
		"name: a\nservices: {w: {image: i}, x: {image: i}}":  "exactly one",
		"name: a\nvolumes: {}\nservices: {w: {image: i}}":    "volumes",
		"services: {w: {image: i}}":                          "name",
		"name: A_B\nservices: {w: {image: i}}":               "invalid app name",
		service("image: j"):                                  "already defined",
		"name: a\nservices: {w: {image: i}}\n---\nname: b\n": "more than one",
	} {
		if _, _, err := Parse([]byte(file)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want mention of %q", file, err, want)
		}
	}
}

func TestParseSecrets(t *testing.T) {
	m, _, err := Parse([]byte(`
name: shop
services:
  web:
    image: nginx
    secrets:
      - SESSION_KEY
      - DB_PASSWORD
      - {source: tls.key, target: /etc/app/tls.key}
secrets:
  SESSION_KEY: {external: true}
  DB_PASSWORD: {external: true, x-orchestrator: {global: shared-db}}
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []types.ServiceSecret{
		{Name: "SESSION_KEY"},
		{Name: "DB_PASSWORD", Scope: types.SecretScopeGlobal, Global: "shared-db"},
		{Name: "tls.key", Target: "/etc/app/tls.key"},
	}
	if !slices.Equal(m.Secrets, want) {
		t.Fatalf("secrets = %+v", m.Secrets)
	}
}

func TestParseRefusesSecrets(t *testing.T) {
	for name, extra := range map[string]string{
		"value from a file":  "    secrets: [A]\nsecrets:\n  A: {file: ./a.txt}\n",
		"declared, not used": "    secrets: [A]\nsecrets:\n  B: {external: true}\n",
		"env delivery":       "    secrets:\n      - {source: A, as: env}\n",
		"relative target":    "    secrets:\n      - {source: A, target: a}\n",
		"listed twice":       "    secrets: [A, A]\n",
	} {
		if _, _, err := Parse([]byte("name: shop\nservices:\n  web:\n    image: nginx\n" + extra)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
