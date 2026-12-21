package appfile

import (
	"bytes"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/pkg/types"
)

type outFile struct {
	Name     string                `yaml:"name"`
	Services map[string]outService `yaml:"services"`
	Secrets  map[string]outSecret  `yaml:"secrets,omitempty"`
}

type outService struct {
	Image       string            `yaml:"image"`
	Ports       []string          `yaml:"ports,omitempty"`
	Environment map[string]string `yaml:"environment,omitempty"`
	Secrets     []any             `yaml:"secrets,omitempty"`
	Deploy      map[string]int    `yaml:"deploy,omitempty"`
	Cluster     map[string]string `yaml:"x-orchestrator,omitempty"`
}

type outSecret struct {
	External bool              `yaml:"external"`
	Cluster  map[string]string `yaml:"x-orchestrator,omitempty"`
}

// Marshal writes m as a Compose file that Parse reads back to the same app. The
// original file is not kept, so its comments and ignored settings are not there.
//
// With hideEnv each environment value is written as ${NAME}: docker compose
// takes it from the shell, and ctl deploy refuses the file rather than deploy a
// placeholder.
func Marshal(m types.AppManifest, hideEnv bool) ([]byte, error) {
	service := outService{Image: m.Image}
	if m.Port != 0 {
		service.Ports = []string{strconv.FormatUint(uint64(m.Port), 10)}
	}
	if len(m.Env) > 0 {
		service.Environment = maps.Clone(m.Env)
		for name, value := range m.Env {
			if hideEnv {
				service.Environment[name] = "${" + name + "}"
			} else {
				service.Environment[name] = strings.ReplaceAll(value, "$", "$$")
			}
		}
	}
	if m.Replicas > 1 {
		service.Deploy = map[string]int{"replicas": m.Replicas}
	}
	cluster := map[string]string{}
	if m.Health != "" {
		cluster["health"] = m.Health
	}
	if m.Domain != "" {
		cluster["domain"] = m.Domain
	}
	service.Cluster = cluster

	file := outFile{Name: m.Name, Secrets: map[string]outSecret{}}
	for _, sec := range m.Secrets {
		if sec.Target != "" {
			service.Secrets = append(service.Secrets, map[string]string{"source": sec.Name, "target": sec.Target})
		} else {
			service.Secrets = append(service.Secrets, sec.Name)
		}
		entry := outSecret{External: true}
		if sec.EffectiveScope() == types.SecretScopeGlobal {
			entry.Cluster = map[string]string{"global": sec.GlobalName()}
		}
		file.Secrets[sec.Name] = entry
	}
	file.Services = map[string]outService{m.Name: service}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(file); err != nil {
		return nil, fmt.Errorf("write compose file: %w", err)
	}
	return buf.Bytes(), nil
}
