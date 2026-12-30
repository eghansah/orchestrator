package types

import "testing"

func TestStackEnvSecretValidation(t *testing.T) {
	check := func(service string, secrets ...ServiceSecret) error {
		yaml := "services:\n  web:\n" + service + "\n  db:\n    image: postgres\n"
		return ValidateWorkloadSecrets(Workload{Kind: KindStack, Stack: &ComposeStackSpec{Name: "s", ComposeYAML: yaml, Secrets: secrets}})
	}
	a := ServiceSecret{Service: "web", Name: "a", Env: "PW"}
	if err := check("    image: nginx", a, ServiceSecret{Service: "db", Name: "a", Env: "PW"}); err != nil {
		t.Fatal(err)
	}
	for name, service := range map[string]string{
		"build":         "    build: .",
		"variable":      "    image: ${IMG}",
		"already set":   "    image: nginx\n    environment: [PW=x]",
		"already a key": "    image: nginx\n    environment: {PW: x}",
	} {
		if check(service, a) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if check("    image: nginx", a, ServiceSecret{Service: "web", Name: "b", Env: "PW"}) == nil {
		t.Error("one variable set twice: accepted")
	}
}
