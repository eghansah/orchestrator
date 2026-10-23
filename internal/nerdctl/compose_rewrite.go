package nerdctl

import (
	"fmt"
	"slices"
	"strings"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
	"gopkg.in/yaml.v3"
)

// rewriteComposePorts replaces short-form port declarations in a compose YAML
// with loopback bindings using the FSM-assigned AllocatedPorts, e.g.:
//
//   - "8080:80"  →  - "127.0.0.1:30001:80/tcp"
//   - "80"       →  - "127.0.0.1:30001:80/tcp"
//
// Lines that don't match a known container port are left unchanged.
// Long-form (target:/published:) entries are not rewritten.
func rewriteComposePorts(yaml string, allocations []types.PortAllocation) string {
	if len(allocations) == 0 {
		return yaml
	}
	type binding struct {
		allocated uint32
		proto     string
	}
	// Group allocations by container port as an ordered slice. Multiple services
	// exposing the same container port each get their own entry in the slice.
	byContainer := make(map[uint32][]binding, len(allocations))
	for _, pa := range allocations {
		if pa.AllocatedPort == 0 {
			continue
		}
		proto := pa.Protocol
		if proto == "" {
			proto = "tcp"
		}
		byContainer[pa.ContainerPort] = append(byContainer[pa.ContainerPort], binding{pa.AllocatedPort, proto})
	}

	// counters tracks how many times each container port has been rewritten so
	// far, used to pick the correct binding from the slice above.
	counters := make(map[uint32]int)

	lines := strings.Split(yaml, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
		val = strings.Trim(val, "\"'")

		containerPort, _ := internraft.PortContainerSide(val)
		if containerPort == 0 {
			continue
		}
		bindings := byContainer[containerPort]
		idx := counters[containerPort]
		if idx >= len(bindings) {
			continue
		}
		b := bindings[idx]
		counters[containerPort]++
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		lines[i] = fmt.Sprintf(`%s- "127.0.0.1:%d:%d/%s"`, indent, b.allocated, containerPort, b.proto)
	}
	return strings.Join(lines, "\n")
}

// injectMeshNetwork rewrites a compose YAML so that every service is attached
// to networkName (an externally-managed nerdctl network, e.g. "mesh0") in
// addition to whatever networks the service already uses. Services that had no
// explicit networks key are given [default, networkName] so the project's
// implicit default network is preserved. The top-level networks block gains
// networkName marked external:true. Returns the original string unchanged if
// networkName is empty or the YAML cannot be parsed.
func injectMeshNetwork(input, networkName string) string {
	if networkName == "" {
		return input
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(input), &doc); err != nil || doc == nil {
		return input
	}

	// Ensure top-level networks section exists and declares networkName.
	topNets := ensureStringMap(doc, "networks")
	topNets[networkName] = map[string]any{"external": true}

	needsDefault := false
	services, _ := doc["services"].(map[string]any)
	for _, sv := range services {
		svc, ok := sv.(map[string]any)
		if !ok {
			continue
		}
		existing := svcNetworkNames(svc)
		if slices.Contains(existing, networkName) {
			continue // already attached
		}
		if len(existing) == 0 {
			// Service relies on the implicit default — make it explicit so we
			// can attach mesh0 alongside it without dropping it.
			svc["networks"] = []any{"default", networkName}
			needsDefault = true
		} else {
			nets := make([]any, len(existing)+1)
			for i, n := range existing {
				nets[i] = n
			}
			nets[len(existing)] = networkName
			svc["networks"] = nets
		}
	}
	if needsDefault {
		if _, declared := topNets["default"]; !declared {
			topNets["default"] = nil // let compose create it
		}
	}

	out, err := yaml.Marshal(doc)
	if err != nil {
		return input
	}
	return string(out)
}

// injectSecretVolumes rewrites a compose YAML so that each service named in
// files gets a read-only bind-mount volume for its secret, pointing at the
// already-materialized tmpfs staging file at stagingDir/<service>/<name>.
// Entries with an empty Service are skipped (those belong to single
// containers, which never go through compose). Returns the input unchanged
// if there's nothing to inject or the YAML can't be parsed.
func injectSecretVolumes(input, stagingDir string, files []types.ResolvedSecretFile) string {
	if len(files) == 0 {
		return input
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(input), &doc); err != nil || doc == nil {
		return input
	}
	services, _ := doc["services"].(map[string]any)
	if services == nil {
		return input
	}
	modified := false
	for _, f := range files {
		if f.Service == "" {
			continue
		}
		sv, ok := services[f.Service]
		if !ok {
			continue
		}
		svc, ok := sv.(map[string]any)
		if !ok {
			continue
		}
		mount := fmt.Sprintf("%s/%s/%s:%s:ro", stagingDir, f.Service, f.Name, f.Target)
		svc["volumes"] = append(svcVolumeEntries(svc), mount)
		modified = true
	}
	if !modified {
		return input
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return input
	}
	return string(out)
}

// injectLastCommandLabel rewrites a compose YAML so that every service
// carries value under the orchestrator.last-command label. See
// injectServiceLabel.
func injectLastCommandLabel(input, value string) string {
	return injectServiceLabel(input, lastCommandLabel, value)
}

// injectServiceLabel rewrites a compose YAML so that every service carries
// value under key, in addition to whatever labels it already declares (an
// existing value for key is replaced). Handles both list-form
// ("- KEY=VALUE") and map-form (KEY: VALUE) labels; services with no
// existing labels get list form, matching the short-form convention used
// elsewhere in this file (e.g. injectSecretVolumes). Returns the input
// unchanged if the YAML can't be parsed.
func injectServiceLabel(input, key, value string) string {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(input), &doc); err != nil || doc == nil {
		return input
	}
	services, _ := doc["services"].(map[string]any)
	if services == nil {
		return input
	}
	entry := fmt.Sprintf("%s=%s", key, value)
	for _, sv := range services {
		svc, ok := sv.(map[string]any)
		if !ok {
			continue
		}
		if labels, ok := svc["labels"].(map[string]any); ok {
			labels[key] = value
			continue
		}
		var kept []any
		for _, l := range svcLabelEntries(svc) {
			if str, ok := l.(string); ok && strings.HasPrefix(str, key+"=") {
				continue
			}
			kept = append(kept, l)
		}
		svc["labels"] = append(kept, entry)
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return input
	}
	return string(out)
}

// injectComposeDNS supplies the same resolver and search domains as managed
// standalone containers. Explicit per-service DNS settings take precedence.
func injectComposeDNS(input, ip string, port uint32) string {
	if ip == "" {
		return input
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(input), &doc); err != nil || doc == nil {
		return input
	}
	services, _ := doc["services"].(map[string]any)
	for _, value := range services {
		svc, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, explicit := svc["dns"]; explicit {
			continue
		}
		svc["dns"] = []any{ip}
		if _, explicit := svc["dns_search"]; !explicit {
			svc["dns_search"] = []any{"svc.local", "mesh"}
		}
		if port != 0 && port != 53 {
			options, _ := svc["dns_opt"].([]any)
			svc["dns_opt"] = append(options, fmt.Sprintf("port:%d", port))
		}
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return input
	}
	return string(out)
}

// svcLabelEntries returns the existing list-form "labels" of a service as
// []any (nil if absent or not list-shaped).
func svcLabelEntries(svc map[string]any) []any {
	v, _ := svc["labels"].([]any)
	return v
}

// svcVolumeEntries returns the existing "volumes" list of a service as
// []any (nil if absent or not list-shaped — the orchestrator only ever
// injects short-form bind mounts, so long-form map entries aren't expected).
func svcVolumeEntries(svc map[string]any) []any {
	v, _ := svc["volumes"].([]any)
	return v
}

// ensureStringMap returns the map[string]any at parent[key], creating
// it if absent or if the existing value is not that type.
func ensureStringMap(parent map[string]any, key string) map[string]any {
	if v, ok := parent[key].(map[string]any); ok {
		return v
	}
	m := make(map[string]any)
	parent[key] = m
	return m
}

// svcNetworkNames returns the list of network names declared in a service map.
// Handles both list form ([]any) and map form (map[string]any).
func svcNetworkNames(svc map[string]any) []string {
	v, ok := svc["networks"]
	if !ok {
		return nil
	}
	switch nv := v.(type) {
	case []any:
		names := make([]string, 0, len(nv))
		for _, item := range nv {
			if s, ok := item.(string); ok {
				names = append(names, s)
			}
		}
		return names
	case map[string]any:
		names := make([]string, 0, len(nv))
		for k := range nv {
			names = append(names, k)
		}
		return names
	}
	return nil
}
