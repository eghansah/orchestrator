package types

import "testing"

func TestStackSecretsRefuseClashingComposeMounts(t *testing.T) {
	for name, tc := range map[string]struct {
		service string
		ok      bool
	}{
		"plain":                  {`{image: a, volumes: ["data:/var/lib/data", "/run/secrets/x:/etc/x:ro"]}`, true},
		"bind over directory":    {`{image: a, volumes: ["./s:/run/secrets"]}`, false},
		"bind inside":            {`{image: a, volumes: ["./s:/run/secrets/x:ro"]}`, false},
		"long form":              {`{image: a, volumes: [{type: bind, source: ./s, target: /run/secrets/x}]}`, false},
		"tmpfs":                  {`{image: a, tmpfs: "/run/secrets:size=1m"}`, false},
		"compose secret":         {`{image: a, secrets: [pw]}`, false},
		"compose secret outside": {`{image: a, secrets: [{source: pw, target: /etc/pw}]}`, true},
		"compose config":         {`{image: a, configs: [cfg]}`, true},
	} {
		w := Workload{Kind: KindStack, Stack: &ComposeStackSpec{
			Name: "shop", ComposeYAML: "services: {api: " + tc.service + "}",
			Secrets: []ServiceSecret{{Service: "api", Name: "A"}},
		}}
		if err := ValidateWorkloadSecrets(w); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
