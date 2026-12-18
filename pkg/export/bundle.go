// Package export provides the portable ClusterExport bundle format used to
// migrate configuration between orchestrator instances.
package export

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

const apiVersion = "orchestrator/v1"

// Bundle is the top-level export document.
type Bundle struct {
	APIVersion       string                  `yaml:"api_version"`
	ExportedAt       time.Time               `yaml:"exported_at"`
	IngressTLSPolicy *types.IngressTLSPolicy `yaml:"ingress_tls_policy,omitempty"`
	Workloads        []WorkloadEntry         `yaml:"workloads,omitempty"`
	Domains          []DomainEntry           `yaml:"domains,omitempty"`
	IngressRules     []IngressEntry          `yaml:"ingress_rules,omitempty"`
	Services         []ServiceEntry          `yaml:"services,omitempty"`
	// HeadlessServices reference their target by workload name and kind,
	// resolved to the importing cluster's workload IDs.
	HeadlessServices []HeadlessEntry `yaml:"headless_services,omitempty"`
	Secrets          []SecretEntry   `yaml:"secrets,omitempty"`
	ConfigValues     []ConfigEntry   `yaml:"config_values,omitempty"`
	Registries       []RegistryEntry `yaml:"registries,omitempty"`
	Templates        []TemplateEntry `yaml:"templates,omitempty"`
	// Apps are exported as what their live release runs. The workload and
	// ingress rule they own are left out; importing deploys the app again.
	Apps []AppEntry `yaml:"apps,omitempty"`
}

type AppEntry struct {
	Manifest types.AppManifest `yaml:"manifest"`
	Image    string            `yaml:"image"` // pinned by digest
}

type WorkloadEntry struct {
	Kind      string                  `yaml:"kind"` // "container" | "stack"
	Container *types.ContainerSpec    `yaml:"container,omitempty"`
	Stack     *types.ComposeStackSpec `yaml:"stack,omitempty"`
}

type DomainEntry struct {
	Name              string `yaml:"name"`
	TLSCert           string `yaml:"tls_cert,omitempty"`
	TLSKey            string `yaml:"tls_key,omitempty"`
	CSR               string `yaml:"csr,omitempty"`
	Enabled           bool   `yaml:"enabled"`
	CertificateSource string `yaml:"certificate_source,omitempty"`
	PKIMount          string `yaml:"pki_mount,omitempty"`
	PKIRole           string `yaml:"pki_role,omitempty"`
	CertTTLSeconds    uint32 `yaml:"cert_ttl_seconds,omitempty"`
	ACMEEmail         string `yaml:"acme_email,omitempty"` // the account key is not exported; the importing cluster registers its own
	ACMEDirectory     string `yaml:"acme_directory,omitempty"`
}

type IngressEntry struct {
	Name                   string `yaml:"name,omitempty"`
	DomainName             string `yaml:"domain_name"` // resolved to domain ID on import
	Host                   string `yaml:"host,omitempty"`
	PathPrefix             string `yaml:"path_prefix,omitempty"`
	StripPrefix            bool   `yaml:"strip_prefix,omitempty"`
	ContainerFQDN          string `yaml:"container_fqdn"`
	ContainerPort          uint32 `yaml:"container_port"`
	ResponseTimeoutSeconds uint32 `yaml:"response_timeout_seconds,omitempty"`
}

type ServiceEntry struct {
	Name          string `yaml:"name"`
	ContainerFQDN string `yaml:"container_fqdn"`
	ContainerPort uint32 `yaml:"container_port"`
}

type HeadlessEntry struct {
	Name           string `yaml:"name"`
	ContainerPort  uint32 `yaml:"container_port"`
	WorkloadKind   string `yaml:"workload_kind"` // "container" | "stack"
	WorkloadName   string `yaml:"workload_name"` // top-level workload (replica group parent)
	Selection      string `yaml:"selection"`     // "group" | "replica"
	ReplicaIndex   int    `yaml:"replica_index,omitempty"`
	ComposeService string `yaml:"compose_service,omitempty"`
	Ordinal        int    `yaml:"ordinal,omitempty"`
}

type SecretEntry struct {
	Name    string `yaml:"name"`
	BaoPath string `yaml:"bao_path,omitempty"`
}

// ConfigEntry carries the real value — unlike SecretEntry, config values
// aren't sensitive, so export/import can fully round-trip them.
type ConfigEntry struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type RegistryEntry struct {
	Name     string `yaml:"name"`
	URL      string `yaml:"url"`
	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
}

type TemplateEntry struct {
	Name        string                  `yaml:"name"`
	Description string                  `yaml:"description,omitempty"`
	Kind        string                  `yaml:"kind"` // "container" | "stack"
	Container   *types.ContainerSpec    `yaml:"container,omitempty"`
	Stack       *types.ComposeStackSpec `yaml:"stack,omitempty"`
}

// FromState builds an export bundle from a cluster state snapshot.
// Runtime-only data (NodeID, port allocations, mesh addresses) is excluded.
func FromState(state internraft.ClusterState) Bundle {
	b := Bundle{
		APIVersion: apiVersion,
		ExportedAt: time.Now().UTC(),
	}
	if state.IngressTLSPolicy != nil {
		policy := *state.IngressTLSPolicy
		b.IngressTLSPolicy = &policy
	}

	owned := make(map[string]bool)
	for _, name := range slices.Sorted(maps.Keys(state.Apps)) {
		app := state.Apps[name]
		if app.Detached {
			continue
		}
		owned[types.AppObjectID(name)] = true
		for _, r := range app.Releases {
			if r.Number == app.Live && !app.Removing {
				b.Apps = append(b.Apps, AppEntry{Manifest: r.Manifest, Image: r.Image})
			}
		}
	}

	for _, wl := range state.Workloads {
		if owned[wl.ID] {
			continue
		}
		// Replica children are derived runtime instances. Export only the parent
		// definition; import will let the reconciler fan it out again.
		if wl.GroupName != "" {
			continue
		}
		e := WorkloadEntry{}
		switch {
		case wl.Container != nil:
			e.Kind = "container"
			spec := *wl.Container
			e.Container = &spec
		case wl.Stack != nil:
			e.Kind = "stack"
			spec := *wl.Stack
			spec.ResolvedEnv = nil // strip runtime secret values
			e.Stack = &spec
		}
		b.Workloads = append(b.Workloads, e)
	}

	for _, d := range state.Domains {
		b.Domains = append(b.Domains, DomainEntry{
			Name:              d.Name,
			TLSCert:           d.TLSCert,
			TLSKey:            d.TLSKey,
			CSR:               d.CSR,
			Enabled:           d.Enabled,
			CertificateSource: d.CertificateSource,
			PKIMount:          d.PKIMount,
			PKIRole:           d.PKIRole,
			CertTTLSeconds:    d.CertTTLSeconds,
			ACMEEmail:         d.ACMEEmail,
			ACMEDirectory:     d.ACMEDirectory,
		})
	}

	// Build ID → name map for ingress cross-references.
	domainNames := make(map[string]string)
	for _, d := range state.Domains {
		domainNames[d.ID] = d.Name
	}
	for _, r := range state.IngressRules {
		if owned[r.ID] {
			continue
		}
		b.IngressRules = append(b.IngressRules, IngressEntry{
			Name:                   r.Name,
			DomainName:             domainNames[r.DomainID],
			Host:                   r.Host,
			PathPrefix:             r.PathPrefix,
			StripPrefix:            r.StripPrefix,
			ContainerFQDN:          r.ContainerFQDN,
			ContainerPort:          r.ContainerPort,
			ResponseTimeoutSeconds: r.ResponseTimeoutSeconds,
		})
	}

	for _, svc := range state.Services {
		b.Services = append(b.Services, ServiceEntry{
			Name:          svc.Name,
			ContainerFQDN: svc.ContainerFQDN,
			ContainerPort: svc.ContainerPort,
		})
	}

	for _, hs := range state.HeadlessServices {
		t := hs.Target
		if t.WorkloadName == "" { // legacy ID binding
			wl, ok := state.Workloads[t.WorkloadID]
			if !ok {
				continue // target removed: nothing portable to point at
			}
			t.WorkloadKind, t.WorkloadName = wl.Kind, wl.Name()
		}
		kind := "container"
		if t.WorkloadKind == types.KindStack {
			kind = "stack"
		}
		b.HeadlessServices = append(b.HeadlessServices, HeadlessEntry{
			Name: hs.Name, ContainerPort: hs.ContainerPort, WorkloadKind: kind, WorkloadName: t.WorkloadName,
			Selection: string(hs.Target.Selection), ReplicaIndex: hs.Target.ReplicaIndex,
			ComposeService: hs.Target.ComposeService, Ordinal: hs.Target.Ordinal,
		})
	}

	for _, sec := range state.Secrets {
		b.Secrets = append(b.Secrets, SecretEntry{
			Name:    sec.Name,
			BaoPath: sec.BaoPath,
		})
	}

	for _, cv := range state.ConfigValues {
		b.ConfigValues = append(b.ConfigValues, ConfigEntry{
			Name:  cv.Name,
			Value: cv.Value,
		})
	}

	for _, reg := range state.Registries {
		b.Registries = append(b.Registries, RegistryEntry{
			Name:     reg.Name,
			URL:      reg.URL,
			Username: reg.Username,
			Password: reg.Password,
		})
	}

	for _, t := range state.Templates {
		b.Templates = append(b.Templates, toTemplateEntry(t))
	}

	return b
}

func toTemplateEntry(t types.WorkloadTemplate) TemplateEntry {
	e := TemplateEntry{Name: t.Name, Description: t.Description}
	switch {
	case t.Container != nil:
		e.Kind = "container"
		spec := *t.Container
		e.Container = &spec
	case t.Stack != nil:
		e.Kind = "stack"
		spec := *t.Stack
		e.Stack = &spec
	}
	return e
}

// Marshal serializes the bundle to YAML.
func (b *Bundle) Marshal() ([]byte, error) {
	return yaml.Marshal(b)
}

// TemplateBundle is the portable single-template export format, used to
// share or back up one template independent of a full cluster bundle.
type TemplateBundle struct {
	APIVersion string        `yaml:"api_version"`
	Template   TemplateEntry `yaml:"template"`
}

// TemplateFromWorkload builds a single-template export bundle.
func TemplateFromWorkload(t types.WorkloadTemplate) TemplateBundle {
	return TemplateBundle{APIVersion: apiVersion, Template: toTemplateEntry(t)}
}

// Marshal serializes the template bundle to YAML.
func (b *TemplateBundle) Marshal() ([]byte, error) {
	return yaml.Marshal(b)
}

// UnmarshalTemplate parses a YAML-encoded single-template bundle. Returns an
// error if the api_version is missing/mismatched or the template has no name.
func UnmarshalTemplate(data []byte) (*TemplateBundle, error) {
	var b TemplateBundle
	if err := yaml.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse template bundle: %w", err)
	}
	if b.APIVersion != apiVersion {
		return nil, fmt.Errorf("unsupported api_version %q (expected %q)", b.APIVersion, apiVersion)
	}
	if b.Template.Name == "" {
		return nil, fmt.Errorf("template bundle missing name")
	}
	if err := validateTemplateEntry(b.Template); err != nil {
		return nil, err
	}
	return &b, nil
}

// Unmarshal parses a YAML-encoded bundle. Returns an error if the api_version
// is missing or does not match.
func Unmarshal(data []byte) (*Bundle, error) {
	var b Bundle
	if err := yaml.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse bundle: %w", err)
	}
	if b.APIVersion != apiVersion {
		return nil, fmt.Errorf("unsupported api_version %q (expected %q)", b.APIVersion, apiVersion)
	}
	if b.IngressTLSPolicy != nil {
		if err := b.IngressTLSPolicy.Validate(); err != nil {
			return nil, fmt.Errorf("ingress TLS policy: %w", err)
		}
	}
	for i, e := range b.Workloads {
		if err := validateWorkloadEntry(e); err != nil {
			return nil, fmt.Errorf("workload %d: %w", i, err)
		}
	}
	for i, e := range b.Templates {
		if err := validateTemplateEntry(e); err != nil {
			return nil, fmt.Errorf("template %d: %w", i, err)
		}
	}
	if err := validateNamedEntries(b); err != nil {
		return nil, err
	}
	return &b, nil
}

func validateNamedEntries(b Bundle) error {
	check := func(kind, name string, seen map[string]bool) error {
		if name == "" {
			return fmt.Errorf("%s name is required", kind)
		}
		if seen[name] {
			return fmt.Errorf("duplicate %s name %q", kind, name)
		}
		seen[name] = true
		return nil
	}
	seen := map[string]bool{}
	for _, e := range b.Domains {
		if err := check("domain", e.Name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.Secrets {
		if err := check("secret", e.Name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.ConfigValues {
		if err := check("config value", e.Name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.Registries {
		if err := check("registry", e.Name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.Services {
		if err := check("service", e.Name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.HeadlessServices {
		if err := check("headless service", strings.ToLower(e.Name), seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.Workloads {
		name := ""
		if e.Container != nil {
			name = e.Container.Name
		}
		if e.Stack != nil {
			name = e.Stack.Name
		}
		if err := check("workload", name, seen); err != nil {
			return err
		}
	}
	seen = map[string]bool{}
	for _, e := range b.Templates {
		if err := check("template", e.Name, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkloadEntry(e WorkloadEntry) error {
	switch e.Kind {
	case "container":
		if e.Container == nil || e.Stack != nil {
			return fmt.Errorf("container workload must contain only a container spec")
		}
		if e.Container.Name == "" {
			return fmt.Errorf("container workload name is required")
		}
	case "stack":
		if e.Stack == nil || e.Container != nil {
			return fmt.Errorf("stack workload must contain only a stack spec")
		}
		if e.Stack.Name == "" {
			return fmt.Errorf("stack workload name is required")
		}
	default:
		return fmt.Errorf("unsupported workload kind %q", e.Kind)
	}
	return nil
}

func validateTemplateEntry(e TemplateEntry) error {
	if e.Name == "" {
		return fmt.Errorf("template name is required")
	}
	switch e.Kind {
	case "container":
		if e.Container == nil || e.Stack != nil {
			return fmt.Errorf("container template must contain only a container spec")
		}
	case "stack":
		if e.Stack == nil || e.Container != nil {
			return fmt.Errorf("stack template must contain only a stack spec")
		}
	default:
		return fmt.Errorf("unsupported template kind %q", e.Kind)
	}
	return nil
}
