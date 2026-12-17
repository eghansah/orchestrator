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
		case key == "name" || key == "services":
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
				n, isInt := v.(int)
				if k != "replicas" || !isInt || n < 1 {
					return manifest, nil, fmt.Errorf("deploy.%s is not supported; only replicas, 1 or more", k)
				}
				manifest.Replicas = n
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
