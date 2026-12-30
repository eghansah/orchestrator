// Package appfile reads an app definition written in the Compose format.
//
// Only a part of Compose is supported. Anything else is refused by name: a
// setting that was quietly ignored would be worse than an error.
package appfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/eghansah/orchestrator/pkg/types"
)

// Parse reads one app from a Compose file. notices lists things the file asks
// for that are accepted but have no effect on the cluster.
func Parse(data []byte) (manifest types.AppManifest, notices []string, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return manifest, nil, fmt.Errorf("read compose file: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return manifest, nil, errors.New("compose file holds more than one document")
	}

	for _, key := range slices.Sorted(maps.Keys(doc)) {
		switch {
		case key == "name" || key == "services" || key == "secrets":
		case key == "version":
			notices = append(notices, "version is obsolete and ignored")
		case key == "x-orchestrator":
			return manifest, nil, errors.New("x-orchestrator belongs under the service")
		case strings.HasPrefix(key, "x-"):
		default:
			return manifest, nil, fmt.Errorf("top-level %q is not supported", key)
		}
	}
	if manifest.Name, err = text(doc["name"], "name"); err != nil {
		return manifest, nil, err
	}
	services, ok := doc["services"].(map[string]any)
	if !ok || len(services) != 1 {
		return manifest, nil, errors.New("exactly one service is supported for now")
	}
	var service map[string]any
	for name, v := range services {
		if service, ok = v.(map[string]any); !ok {
			return manifest, nil, fmt.Errorf("service %q is empty", name)
		}
	}

	declared, err := declaredSecrets(doc["secrets"])
	if err != nil {
		return manifest, nil, err
	}
	used := map[string]bool{}

	ports := map[uint32]bool{}
	manifest.Replicas = 1
	for _, key := range slices.Sorted(maps.Keys(service)) {
		value := service[key]
		switch {
		case key == "image":
			if manifest.Image, err = text(value, "image"); err != nil {
				return manifest, nil, err
			}
		case key == "environment":
			if manifest.Env, err = environment(value); err != nil {
				return manifest, nil, err
			}
		case key == "secrets":
			list, ok := value.([]any)
			if !ok {
				return manifest, nil, errors.New("secrets must be a list")
			}
			for _, entry := range list {
				secret, err := serviceSecret(entry)
				if err != nil {
					return manifest, nil, fmt.Errorf("secrets: %w", err)
				}
				used[secret.source] = true
				if global := declared[secret.source]; global != "" {
					secret.Scope = types.SecretScopeGlobal
					if global != secret.Name {
						secret.Global = global
					}
				}
				manifest.Secrets = append(manifest.Secrets, secret.ServiceSecret)
			}
		case key == "expose" || key == "ports":
			list, ok := value.([]any)
			if !ok {
				return manifest, nil, fmt.Errorf("%s must be a list", key)
			}
			for _, entry := range list {
				port, hostSide, err := containerPort(entry)
				if err != nil {
					return manifest, nil, fmt.Errorf("%s: %w", key, err)
				}
				if hostSide != "" {
					notices = append(notices, fmt.Sprintf("host side %q of a port is ignored; the cluster assigns one", hostSide))
				}
				ports[port] = true
			}
		case key == "deploy":
			deploy, ok := value.(map[string]any)
			if !ok {
				return manifest, nil, errors.New("deploy must be a mapping")
			}
			for k, v := range deploy {
				switch k {
				case "replicas":
					n, isInt := v.(int)
					if !isInt || n < 1 {
						return manifest, nil, errors.New("deploy.replicas must be 1 or more")
					}
					manifest.Replicas = n
				case "resources":
					section, ok := v.(map[string]any)
					if !ok || len(section) != 1 || section["limits"] == nil {
						return manifest, nil, errors.New("deploy.resources accepts only limits, which are also reserved")
					}
					limits, ok := section["limits"].(map[string]any)
					if !ok {
						return manifest, nil, errors.New("deploy.resources.limits must be a mapping")
					}
					for name, value := range limits {
						if err := limit(&manifest, name, value); err != nil {
							return manifest, nil, fmt.Errorf("deploy.resources.limits: %w", err)
						}
					}
				default:
					return manifest, nil, fmt.Errorf("deploy.%s is not supported; only replicas and resources", k)
				}
			}
		case key == "cpus" || key == "mem_limit":
			if err := limit(&manifest, map[string]string{"cpus": "cpus", "mem_limit": "memory"}[key], value); err != nil {
				return manifest, nil, err
			}
		case key == "restart":
			if value != "always" && value != "unless-stopped" {
				return manifest, nil, fmt.Errorf("restart %v is not supported; apps are always restarted", value)
			}
		case key == "x-orchestrator":
			ext, ok := value.(map[string]any)
			if !ok {
				return manifest, nil, errors.New("x-orchestrator must be a mapping")
			}
			for k, v := range ext {
				switch k {
				case "health":
					manifest.Health, err = text(v, "x-orchestrator.health")
				case "domain":
					manifest.Domain, err = text(v, "x-orchestrator.domain")
				default:
					err = fmt.Errorf("x-orchestrator.%s is not supported yet", k)
				}
				if err != nil {
					return manifest, nil, err
				}
			}
		case strings.HasPrefix(key, "x-"):
		default:
			return manifest, nil, fmt.Errorf("service setting %q is not supported", key)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(declared)) {
		if !used[name] {
			return manifest, nil, fmt.Errorf("secret %q is declared but the service does not list it", name)
		}
	}
	switch len(ports) {
	case 0:
	case 1:
		for port := range ports {
			manifest.Port = port
		}
	default:
		return manifest, nil, errors.New("only one port is supported for now")
	}
	return manifest, notices, manifest.Validate()
}

// limit sets the CPU or memory limit called name. Compose allows it both on
// the service and under deploy, so the two must not disagree.
func limit(m *types.AppManifest, name string, value any) error {
	s := fmt.Sprint(value)
	switch name {
	case "cpus":
		n, err := types.ParseCPUs(s)
		if err != nil {
			return err
		}
		if m.CPUMillis != 0 && m.CPUMillis != n {
			return errors.New("the CPU limit is given twice, with different values")
		}
		m.CPUMillis = n
	case "memory":
		n, err := types.ParseMemory(s)
		if err != nil {
			return err
		}
		if m.MemoryBytes != 0 && m.MemoryBytes != n {
			return errors.New("the memory limit is given twice, with different values")
		}
		m.MemoryBytes = n
	default:
		return fmt.Errorf("%s is not supported; only cpus and memory", name)
	}
	return nil
}

// declaredSecrets reads the top-level secrets, mapping each name to the global
// secret it copies, "" for the app's own. Compose needs these entries to run the
// file locally; here they are optional unless a secret is global.
func declaredSecrets(v any) (map[string]string, error) {
	out := map[string]string{}
	if v == nil {
		return out, nil
	}
	entries, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("top-level secrets must be a mapping")
	}
	for name, v := range entries {
		entry, ok := v.(map[string]any)
		if !ok || entry["external"] != true {
			return nil, fmt.Errorf("secret %q needs \"external: true\"; values are set with ctl, never read from files", name)
		}
		out[name] = ""
		for key, value := range entry {
			switch key {
			case "external":
			case "x-orchestrator":
				ext, ok := value.(map[string]any)
				if !ok || len(ext) != 1 || ext["global"] == nil {
					return nil, fmt.Errorf("secret %q: x-orchestrator accepts only global", name)
				}
				global, err := text(ext["global"], "secret "+name+" global")
				if err != nil {
					return nil, err
				}
				out[name] = global
			default:
				return nil, fmt.Errorf("secret %q: %q is not supported", name, key)
			}
		}
	}
	return out, nil
}

type listedSecret struct {
	types.ServiceSecret
	source string // the name it is listed under
}

// serviceSecret reads one entry of a service's secrets: a name, or the long
// form with source and an absolute target.
func serviceSecret(v any) (listedSecret, error) {
	long, ok := v.(map[string]any)
	if !ok {
		name, err := text(v, "secret")
		return listedSecret{ServiceSecret: types.ServiceSecret{Name: name}, source: name}, err
	}
	var out listedSecret
	for key, value := range long {
		if key == "x-orchestrator" {
			ext, ok := value.(map[string]any)
			if !ok || len(ext) != 1 || ext["env"] == nil {
				return out, errors.New("x-orchestrator accepts only env")
			}
			env, err := text(ext["env"], "secret env")
			if err != nil {
				return out, err
			}
			out.Env = env
			continue
		}
		s, err := text(value, "secret "+key)
		if err != nil {
			return out, err
		}
		switch key {
		case "source":
			out.source, out.Name = s, s
		case "target":
			out.Target = s
		case "as":
			return out, errors.New("to set an environment variable use x-orchestrator: {env: NAME}")
		default:
			return out, fmt.Errorf("%q is not supported", key)
		}
	}
	if out.source == "" {
		return out, errors.New("the long form needs a source")
	}
	return out, nil
}

// text reads a string, refusing Compose variable interpolation, which would
// otherwise reach the cluster literally. "$$" is a literal "$".
func text(v any, what string) (string, error) {
	var s string
	switch v := v.(type) {
	case string:
		s = v
	case int, float64, bool:
		s = fmt.Sprint(v)
	case nil:
		return "", fmt.Errorf("%s needs a value", what)
	default:
		return "", fmt.Errorf("%s must be a single value", what)
	}
	if strings.Contains(strings.ReplaceAll(s, "$$", ""), "$") {
		return "", fmt.Errorf("%s: variables are not supported; write the value, or $$$$ for a literal dollar sign", what)
	}
	return strings.ReplaceAll(s, "$$", "$"), nil
}

func environment(v any) (map[string]string, error) {
	env := map[string]string{}
	switch v := v.(type) {
	case map[string]any:
		for name, value := range v {
			s, err := text(value, "environment "+name)
			if err != nil {
				return nil, err
			}
			env[name] = s
		}
	case []any:
		for _, entry := range v {
			s, err := text(entry, "environment entry")
			if err != nil {
				return nil, err
			}
			name, value, ok := strings.Cut(s, "=")
			if !ok {
				return nil, fmt.Errorf("environment %q needs a value; it cannot be taken from this machine", s)
			}
			env[name] = value
		}
	default:
		return nil, errors.New("environment must be a mapping or a list")
	}
	return env, nil
}

// containerPort reads one short-form port entry: "80", "8080:80" or
// "127.0.0.1:8080:80", optionally "/tcp".
func containerPort(v any) (port uint32, hostSide string, err error) {
	s, err := text(v, "port")
	if err != nil {
		return 0, "", errors.New("only the short form, such as \"8080\", is supported")
	}
	s, protocol, _ := strings.Cut(s, "/")
	if protocol != "" && protocol != "tcp" {
		return 0, "", fmt.Errorf("protocol %q is not supported", protocol)
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		hostSide, s = s[:i], s[i+1:]
	}
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return 0, "", fmt.Errorf("invalid port %q", s)
	}
	return uint32(n), hostSide, nil
}
