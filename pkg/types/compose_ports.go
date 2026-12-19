package types

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ComposePort is one entry of a service's ports list. The orchestrator gives
// every entry its own loopback binding, so the order of ComposePorts results
// (document order: services as written, ports as written) is what ties an
// entry to its PortAllocation.
type ComposePort struct {
	Service       string
	ContainerPort uint32
	Protocol      string // tcp (default), udp or sctp
}

// ComposePorts lists the ports declared by a compose file's services. It reads
// the YAML structure, so inline lists (ports: ["5432"]) and block lists are
// equivalent, and "- 80" lines elsewhere (command, volumes, ...) are ignored.
//
// Entries it cannot place — ranges, variables, unknown protocols, aliases —
// are omitted from the result and described in problems; the caller decides
// whether that is fatal (submission) or not (replaying committed state).
func ComposePorts(composeYAML string) (ports []ComposePort, problems []string, err error) {
	doc, err := parseComposeDoc(composeYAML)
	if err != nil || doc == nil {
		return nil, nil, err
	}
	scanComposePorts(doc, func(p composePortRef) {
		if p.problem != "" {
			problems = append(problems, p.problem)
			return
		}
		ports = append(ports, p.ComposePort)
	})
	return ports, problems, nil
}

// ValidateComposePorts refuses a compose file whose ports the orchestrator
// cannot rewrite to cluster-assigned loopback bindings. Run it on submission:
// a rootless node cannot allocate host ports itself, so an entry that slips
// through only fails later, at placement, and is retried.
func ValidateComposePorts(composeYAML string) error {
	_, problems, err := ComposePorts(composeYAML)
	if err != nil {
		return fmt.Errorf("compose file is not valid YAML: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("unsupported compose ports: %s", strings.Join(problems, "; "))
	}
	return nil
}

// RewriteComposePorts replaces each supported port entry with the short-form
// string bind returns for it; bind returns false to leave an entry as written.
// Entries bind is called for follow the order of ComposePorts. Other content,
// including comments, is kept. If the YAML cannot be parsed it is returned
// unchanged.
func RewriteComposePorts(composeYAML string, bind func(ComposePort) (string, bool)) string {
	doc, err := parseComposeDoc(composeYAML)
	if err != nil || doc == nil {
		return composeYAML
	}
	changed := false
	scanComposePorts(doc, func(p composePortRef) {
		if p.problem != "" {
			return
		}
		repl, ok := bind(p.ComposePort)
		if !ok {
			return
		}
		*p.node = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: repl, Style: yaml.DoubleQuotedStyle}
		changed = true
	})
	if !changed {
		return composeYAML
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return composeYAML
	}
	_ = enc.Close()
	return buf.String()
}

type composePortRef struct {
	ComposePort
	node    *yaml.Node
	problem string
}

func parseComposeDoc(composeYAML string) (*yaml.Node, error) {
	if strings.TrimSpace(composeYAML) == "" {
		return nil, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// scanComposePorts calls visit for every entry under services.*.ports, in
// document order.
func scanComposePorts(doc *yaml.Node, visit func(composePortRef)) {
	root := doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	services := mapValue(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(services.Content); i += 2 {
		name, svc := services.Content[i].Value, services.Content[i+1]
		if svc.Kind != yaml.MappingNode {
			continue
		}
		list := mapValue(svc, "ports")
		if list == nil {
			continue
		}
		if list.Kind != yaml.SequenceNode {
			what := "must be a list"
			if list.Kind == yaml.AliasNode {
				what = "is a YAML alias, which is not supported; write the list out"
			}
			visit(composePortRef{problem: fmt.Sprintf("service %q: ports %s", name, what)})
			continue
		}
		for _, item := range list.Content {
			p, problem := composePortEntry(item)
			if problem != "" {
				problem = fmt.Sprintf("service %q: %s", name, problem)
			}
			p.Service = name
			visit(composePortRef{ComposePort: p, node: item, problem: problem})
		}
	}
}

// composePortEntry reads one ports item: a short-form scalar ("80",
// "8080:80/udp", "127.0.0.1:8080:80") or a long-form mapping (target:,
// published:, protocol:).
func composePortEntry(n *yaml.Node) (ComposePort, string) {
	switch n.Kind {
	case yaml.ScalarNode:
		p, err := parseShortPort(n.Value)
		if err != nil {
			return ComposePort{}, fmt.Sprintf("entry %q: %v", n.Value, err)
		}
		return p, ""
	case yaml.MappingNode:
		target := mapValue(n, "target")
		if target == nil || target.Kind != yaml.ScalarNode {
			return ComposePort{}, "long-form port entry needs a numeric target:"
		}
		port, err := containerPortNumber(target.Value)
		if err != nil {
			return ComposePort{}, fmt.Sprintf("long-form target %q: %v", target.Value, err)
		}
		proto := "tcp"
		if pv := mapValue(n, "protocol"); pv != nil && pv.Kind == yaml.ScalarNode && pv.Value != "" {
			proto = strings.ToLower(pv.Value)
		}
		if !validPortProtocol(proto) {
			return ComposePort{}, fmt.Sprintf("long-form target %d: protocol %q is not tcp, udp or sctp", port, proto)
		}
		return ComposePort{ContainerPort: port, Protocol: proto}, ""
	default:
		return ComposePort{}, "port entry must be a string, number or mapping"
	}
}

// parseShortPort reads [[HOST_IP:]HOST_PORT:]CONTAINER_PORT[/PROTOCOL].
func parseShortPort(s string) (ComposePort, error) {
	s = strings.TrimSpace(s)
	proto := "tcp"
	if idx := strings.LastIndex(s, "/"); idx > strings.LastIndex(s, ":") {
		proto = strings.ToLower(s[idx+1:])
		s = s[:idx]
	}
	if !validPortProtocol(proto) {
		return ComposePort{}, fmt.Errorf("protocol %q is not tcp, udp or sctp", proto)
	}
	if strings.Contains(s, "$") {
		return ComposePort{}, fmt.Errorf("variables cannot be resolved before placement; write the port number")
	}
	// The container port is always the last colon-separated segment.
	last := s[strings.LastIndex(s, ":")+1:]
	port, err := containerPortNumber(last)
	if err != nil {
		return ComposePort{}, err
	}
	return ComposePort{ContainerPort: port, Protocol: proto}, nil
}

func containerPortNumber(s string) (uint32, error) {
	if strings.Contains(s, "-") {
		return 0, fmt.Errorf("port ranges are not supported; list each port")
	}
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 32)
	if err != nil || n == 0 || n > 65535 {
		return 0, fmt.Errorf("container port must be a number from 1 to 65535")
	}
	return uint32(n), nil
}

func validPortProtocol(p string) bool { return p == "tcp" || p == "udp" || p == "sctp" }

// mapValue returns the value stored under key in a mapping node, or nil.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
