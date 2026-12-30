package types

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ComposeService is what secret delivery needs to know about one service.
type ComposeService struct {
	Image string
	Binds []string // container paths the compose file itself mounts something at
	// Environment names the variables the compose file sets on the service.
	Environment []string
	// Built means the image comes from build: or the service from extends:,
	// so the file does not say which command it runs.
	Built bool
}

// ComposeServices reads the services of a compose file.
func ComposeServices(composeYAML string) (map[string]ComposeService, error) {
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil, fmt.Errorf("read compose file: %w", err)
	}
	if len(doc.Services) == 0 {
		return nil, errors.New("compose file has no services")
	}
	out := make(map[string]ComposeService, len(doc.Services))
	for name, svc := range doc.Services {
		var s ComposeService
		s.Image, _ = svc["image"].(string)
		s.Built = svc["build"] != nil || svc["extends"] != nil
		switch env := svc["environment"].(type) {
		case map[string]any:
			for k := range env {
				s.Environment = append(s.Environment, k)
			}
		case []any:
			for _, e := range env {
				k, _, _ := strings.Cut(fmt.Sprint(e), "=")
				s.Environment = append(s.Environment, k)
			}
		}
		volumes, _ := svc["volumes"].([]any)
		for _, v := range volumes {
			switch v := v.(type) {
			case string:
				parts := strings.Split(v, ":")
				if len(parts) > 1 {
					parts = parts[1:] // the first part is the source
				}
				s.Binds = append(s.Binds, parts...)
			case map[string]any:
				target, _ := v["target"].(string)
				s.Binds = append(s.Binds, target)
			}
		}
		tmpfs, ok := svc["tmpfs"].([]any)
		if one, isString := svc["tmpfs"].(string); !ok && isString {
			tmpfs = []any{one}
		}
		for _, t := range tmpfs {
			target, _, _ := strings.Cut(fmt.Sprint(t), ":")
			s.Binds = append(s.Binds, target)
		}
		// Compose's own secrets default to /run/secrets/<name>; configs to /<name>.
		for key, defaultDir := range map[string]string{"secrets": "/run/secrets", "configs": "/"} {
			entries, _ := svc[key].([]any)
			for _, e := range entries {
				source, target := "", ""
				switch e := e.(type) {
				case string:
					source = e
				case map[string]any:
					source, _ = e["source"].(string)
					target, _ = e["target"].(string)
				}
				if target == "" {
					target = source
				}
				if !path.IsAbs(target) {
					target = path.Join(defaultDir, target)
				}
				s.Binds = append(s.Binds, target)
			}
		}
		out[name] = s
	}
	return out, nil
}

// underRunSecrets reports whether a container path is /run/secrets or inside it.
func underRunSecrets(target string) bool {
	clean := path.Clean(target)
	return clean == "/run/secrets" || strings.HasPrefix(clean, "/run/secrets/")
}

// checkComposeSecretServices refuses declarations for services the compose
// file lacks, or that already mount something under /run/secrets.
func checkComposeSecretServices(composeYAML string, declaring map[string]bool, declared []ServiceSecret) error {
	services, err := ComposeServices(composeYAML)
	if err != nil {
		return err
	}
	for name := range declaring {
		svc, ok := services[name]
		if !ok {
			return fmt.Errorf("secrets declared for service %q, which the compose file does not have", name)
		}
		for _, target := range svc.Binds {
			if underRunSecrets(target) {
				return fmt.Errorf("service %q mounts %s, which clashes with its declared secrets", name, target)
			}
		}
	}
	for _, s := range declared {
		if s.Env == "" {
			continue
		}
		svc := services[s.Service]
		if svc.Built || svc.Image == "" || strings.Contains(svc.Image, "$") {
			return fmt.Errorf("service %q: delivery as an environment variable needs an image named literally, without build or extends", s.Service)
		}
		if slices.Contains(svc.Environment, s.Env) {
			return fmt.Errorf("service %q: environment variable %s is set twice", s.Service, s.Env)
		}
	}
	return nil
}
