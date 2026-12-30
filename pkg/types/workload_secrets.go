package types

// Per-service workload secrets; see docs/workload-secrets-design.md.

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// WorkloadSecretPrefix is the KV path under which each service's secrets live.
// It is deliberately outside SecretPathPrefix, so the orchestrator's read grant
// on global secrets does not cover it.
const WorkloadSecretPrefix = "orchestrator-workloads/"

// WorkloadAuthMount is the AppRole mount holding one role per service.
const WorkloadAuthMount = "approle-workloads"

// SecretScope says where a declared secret's value comes from.
type SecretScope string

const (
	SecretScopeWorkload SecretScope = "workload" // created in the definition (the default)
	SecretScopeGlobal   SecretScope = "global"   // created on the Secrets page and shared
)

// ServiceSecret declares that a service gets the file /run/secrets/<Name>, or
// the file at Target when set. Only the name is stored; the value lives in
// OpenBao. Name is the file name the service sees; a global secret stored under
// another name gives that name in Global.
type ServiceSecret struct {
	Service string      `yaml:"service,omitempty" json:",omitempty"` // compose service; empty for a single container
	Name    string      `yaml:"name"`
	Scope   SecretScope `yaml:"scope,omitempty" json:",omitempty"`
	Target  string      `yaml:"target,omitempty" json:",omitempty"` // absolute container path; empty means /run/secrets/<Name>
	Global  string      `yaml:"global,omitempty" json:",omitempty"` // global secret copied as Name; empty means Name
	// Env also delivers the value as this environment variable. Only for a
	// file at the default path.
	Env string `yaml:"env,omitempty" json:",omitempty"`
}

// GlobalName is the global secret that a global-scope declaration reads.
func (s ServiceSecret) GlobalName() string {
	if s.Global != "" {
		return s.Global
	}
	return s.Name
}

// EffectiveScope returns the scope with "" resolved to the default.
func (s ServiceSecret) EffectiveScope() SecretScope {
	if s.Scope == "" {
		return SecretScopeWorkload
	}
	return s.Scope
}

var (
	// AppRole role names are case-insensitive, so uppercase is rejected
	// rather than folded. Dots separate stack from service.
	identityPartRe = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?$`)
	// Must match secretNameRe in cmd/secret-fetcher: names become file names.
	serviceSecretNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	envNameRe           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// ValidSecretName reports whether name can be a workload secret's file name.
func ValidSecretName(name string) bool { return serviceSecretNameRe.MatchString(name) }

// ServiceIdentity returns the OpenBao identity of a container (service empty)
// or of one service in a stack.
func ServiceIdentity(workload, service string) (string, error) {
	parts := []string{workload}
	if service != "" {
		parts = append(parts, service)
	}
	for _, p := range parts {
		if !identityPartRe.MatchString(p) {
			return "", fmt.Errorf("%q cannot use workload secrets: names must be lowercase letters, digits, '_' or '-', and not start or end with '-'", p)
		}
	}
	return strings.Join(parts, "."), nil
}

// ValidServiceIdentity reports whether id is a value ServiceIdentity returns.
func ValidServiceIdentity(id string) bool {
	workload, service, dotted := strings.Cut(id, ".")
	return identityPartRe.MatchString(workload) && (!dotted || identityPartRe.MatchString(service))
}

// SecretIdentity is the identity of w's service. Replicas share their
// parent's, so one set of secrets serves all of them.
func (w Workload) SecretIdentity(service string) (string, error) {
	return ServiceIdentity(w.SecretOwnerName(), service)
}

// ValidateWorkloadSecrets checks w's secret declarations and file owners. It
// accepts a workload that declares none.
func ValidateWorkloadSecrets(w Workload) error {
	var declared []ServiceSecret
	var owners map[string]string
	switch {
	case w.Container != nil:
		declared, owners = w.Container.Secrets, w.Container.SecretOwners
	case w.Stack != nil:
		declared, owners = w.Stack.Secrets, w.Stack.SecretOwners
	}

	services := map[string]bool{}
	seen := map[[2]string]bool{}
	variables := map[[2]string]bool{}
	for _, s := range declared {
		if s.Env != "" {
			switch {
			case !envNameRe.MatchString(s.Env):
				return fmt.Errorf("secret %q: invalid environment variable name %q", s.Name, s.Env)
			case s.Target != "":
				return fmt.Errorf("secret %q: give a target path or an environment variable, not both", s.Name)
			case variables[[2]string{s.Service, s.Env}] || w.Container != nil && setsEnv(*w.Container, s.Env):
				return fmt.Errorf("environment variable %s is set twice", s.Env)
			}
			variables[[2]string{s.Service, s.Env}] = true
		}
		if w.Container != nil && s.Service != "" {
			return fmt.Errorf("secret %q: a container has no services", s.Name)
		}
		if w.Stack != nil && s.Service == "" {
			return fmt.Errorf("secret %q: a stack secret needs a service name", s.Name)
		}
		if !ValidSecretName(s.Name) {
			return fmt.Errorf("invalid secret name %q: use letters, digits, '.', '_' or '-', not starting with '.' or '-'", s.Name)
		}
		if scope := s.EffectiveScope(); scope != SecretScopeWorkload && scope != SecretScopeGlobal {
			return fmt.Errorf("secret %q: unknown scope %q; valid: workload|global", s.Name, scope)
		}
		if s.Global != "" && s.EffectiveScope() != SecretScopeGlobal {
			return fmt.Errorf("secret %q: only a global secret can be given another file name", s.Name)
		}
		if err := checkSecretTarget(s); err != nil {
			return err
		}
		if _, err := w.SecretIdentity(s.Service); err != nil {
			return err
		}
		key := [2]string{s.Service, s.Name}
		if seen[key] {
			return fmt.Errorf("secret %q is declared twice for the same service", s.Name)
		}
		seen[key] = true
		services[s.Service] = true
	}
	for service, owner := range owners {
		if !services[service] {
			return fmt.Errorf("secret file owner given for %q, which declares no secrets", service)
		}
		if _, _, err := ParseSecretOwner(owner); err != nil {
			return err
		}
	}
	if w.Stack != nil && len(declared) > 0 {
		if err := checkComposeSecretServices(w.Stack.ComposeYAML, services, declared); err != nil {
			return err
		}
	}
	return checkLegacySecretMounts(w, services)
}

// setsEnv reports whether spec already gives name a value some other way.
func setsEnv(spec ContainerSpec, name string) bool {
	_, secret := spec.SecretRefs[name]
	_, config := spec.ConfigRefs[name]
	return secret || config || slices.ContainsFunc(spec.Env, func(e string) bool {
		k, _, _ := strings.Cut(e, "=")
		return k == name
	})
}

// EnvSecrets reports whether any declaration asks for an environment variable.
func EnvSecrets(secrets []ServiceSecret) bool {
	return slices.ContainsFunc(secrets, func(s ServiceSecret) bool { return s.Env != "" })
}

// checkSecretTarget validates a custom target path. A target under /run/secrets
// is refused: that is where the default files go, so leave it empty instead.
func checkSecretTarget(s ServiceSecret) error {
	if s.Target == "" {
		return nil
	}
	if !path.IsAbs(s.Target) || path.Clean(s.Target) != s.Target || strings.ContainsAny(s.Target, ":,\n") {
		return fmt.Errorf("secret %q: target %q must be a clean absolute path, such as /etc/app/key.pem", s.Name, s.Target)
	}
	if s.Target == "/" || underRunSecrets(s.Target) {
		return fmt.Errorf("secret %q: target %q is not allowed; leave it empty to use /run/secrets/%s", s.Name, s.Target, s.Name)
	}
	return nil
}

// checkLegacySecretMounts refuses an old-style secret mount under /run/secrets
// on a service whose whole /run/secrets directory is about to be mounted.
func checkLegacySecretMounts(w Workload, services map[string]bool) error {
	clash := func(service, target string) error {
		if services[service] && underRunSecrets(target) {
			return fmt.Errorf("mount %s clashes with the service's declared secrets; declare it as a global secret instead", target)
		}
		return nil
	}
	if w.Container != nil {
		for _, v := range w.Container.Volumes {
			target := v.Target
			if v.EffectiveType() == VolumeTypeSecret {
				target = v.SecretTarget()
			}
			if err := clash("", target); err != nil {
				return err
			}
		}
	}
	if w.Stack != nil {
		for _, m := range w.Stack.SecretMounts {
			target := m.Target
			if target == "" {
				target = "/run/secrets/" + m.SecretName
			}
			if err := clash(m.Service, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// ParseSecretOwner parses "uid" or "uid:gid"; gid defaults to uid.
func ParseSecretOwner(owner string) (uid, gid int, err error) {
	u, g, found := strings.Cut(owner, ":")
	if !found {
		g = u
	}
	ids := [2]int{}
	for i, v := range []string{u, g} {
		n, err := strconv.ParseUint(v, 10, 31)
		if err != nil {
			return 0, 0, fmt.Errorf("secret file owner %q must be numeric, as uid or uid:gid", owner)
		}
		ids[i] = int(n)
	}
	return ids[0], ids[1], nil
}

// WorkloadSecretsReady reports why workload secrets cannot be used with this
// connection, or nil. The fetcher runs in a container and trusts only caBundle.
func (c OpenBaoConfig) WorkloadSecretsReady(caBundle string) error {
	u, err := url.Parse(c.Address)
	if c.Address == "" || err != nil {
		return errors.New("workload secrets need OpenBao to be configured")
	}
	if u.Scheme != "https" || c.InsecureSkipVerify {
		return errors.New("workload secrets need a verified https:// OpenBao address")
	}
	host := u.Hostname()
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if ip := net.ParseIP(host); name == "localhost" || strings.HasSuffix(name, ".localhost") || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) {
		return fmt.Errorf("workload secrets cannot use %q: containers cannot reach the host's loopback address", host)
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(caBundle)) {
		return errors.New("workload secrets need OpenBao's CA certificate under Trusted CAs, marked for OpenBao")
	}
	return nil
}

// SecretFetch tells an agent how to run secret-fetcher before a start. It
// holds credentials: never log it or write it to Raft.
type SecretFetch struct {
	Address  string
	CABundle string
	KVMount  string
	Logins   []SecretLogin
}

// SecretLogin is one service's one-time credential.
type SecretLogin struct {
	Service   string // empty for a single container
	Identity  string
	RoleID    string
	WrapToken string   // response-wrapped secret_id
	Require   []string // declared secret names
}
