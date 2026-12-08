package types

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// The hashes were recorded before the secret declaration fields existed. If
// they change, upgrading the cluster replaces every running workload.
func TestSecretFieldsDoNotChangeExistingSpecHashes(t *testing.T) {
	container := Workload{ID: "id", Kind: KindContainer, Container: &ContainerSpec{Name: "web", Image: "nginx", SecretRefs: map[string]string{"A": "a"}}}
	stack := Workload{ID: "id", Kind: KindStack, Stack: &ComposeStackSpec{Name: "shop", ComposeYAML: "services: {}", SecretMounts: []ComposeSecretMount{{Service: "api", SecretName: "k"}}}}
	if got := SpecHash(container); got != "3b56deaffb52df7f49029cb697fcbffc" {
		t.Errorf("container hash = %s", got)
	}
	if got := SpecHash(stack); got != "e4acfcbc118d710960d0f43c705db2dc" {
		t.Errorf("stack hash = %s", got)
	}
	before := SpecHash(container)
	container.Container.Secrets = []ServiceSecret{{Name: "A"}}
	if SpecHash(container) == before {
		t.Error("declaring a secret must change the hash")
	}
}

func TestSecretDeclarationsSurviveProto(t *testing.T) {
	secrets := []ServiceSecret{{Service: "api", Name: "DB_PASS"}, {Service: "api", Name: "ca.pem", Scope: SecretScopeGlobal}}
	owners := map[string]string{"api": "1000:1000"}

	c := ContainerSpecFromProto(ContainerSpecToProto(ContainerSpec{Secrets: secrets, SecretOwners: owners}))
	s := ComposeStackSpecFromProto(ComposeStackSpecToProto(ComposeStackSpec{Secrets: secrets, SecretOwners: owners}))
	for _, got := range [][]ServiceSecret{c.Secrets, s.Secrets} {
		if !reflect.DeepEqual(got, secrets) {
			t.Errorf("secrets = %+v", got)
		}
	}
	if !reflect.DeepEqual(c.SecretOwners, owners) || !reflect.DeepEqual(s.SecretOwners, owners) {
		t.Errorf("owners = %v, %v", c.SecretOwners, s.SecretOwners)
	}
	// A spec without declarations must come back with nil, not empty, slices:
	// the spec hash tells them apart.
	if got := ContainerSpecFromProto(ContainerSpecToProto(ContainerSpec{})); got.Secrets != nil {
		t.Errorf("empty declarations = %#v", got.Secrets)
	}
}

func TestSecretIdentity(t *testing.T) {
	replica := Workload{GroupName: "web", Container: &ContainerSpec{Name: "web-1"}}
	if id, err := replica.SecretIdentity(""); err != nil || id != "web" {
		t.Errorf("replica identity = %q, %v", id, err)
	}
	if id, err := ServiceIdentity("shop", "api"); err != nil || id != "shop.api" || !ValidServiceIdentity(id) {
		t.Errorf("stack identity = %q, %v", id, err)
	}
	for _, bad := range []string{"Billing", "a.b", "a/b", "-a", "a-", "a+b", ""} {
		if _, err := ServiceIdentity(bad, ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, bad := range []string{"a.b.c", "../x", "A", "a.", ""} {
		if ValidServiceIdentity(bad) {
			t.Errorf("identity %q accepted", bad)
		}
	}
}

func TestValidateWorkloadSecrets(t *testing.T) {
	container := func(spec ContainerSpec) Workload { return Workload{Kind: KindContainer, Container: &spec} }
	stack := func(spec ComposeStackSpec) Workload { return Workload{Kind: KindStack, Stack: &spec} }
	one := []ServiceSecret{{Name: "A"}}

	for name, wl := range map[string]Workload{
		"no secrets, any name": container(ContainerSpec{Name: "My.App"}),
		"container":            container(ContainerSpec{Name: "web", Secrets: one, SecretOwners: map[string]string{"": "1000"}}),
		"stack":                stack(ComposeStackSpec{Name: "shop", ComposeYAML: "services: {api: {image: a}, db: {image: b}}", Secrets: []ServiceSecret{{Service: "api", Name: "A"}, {Service: "db", Name: "A"}}}),
		"unrelated volume":     container(ContainerSpec{Name: "web", Secrets: one, Volumes: []VolumeMount{{Source: "/data", Target: "/data"}}}),
	} {
		if err := ValidateWorkloadSecrets(wl); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, tc := range map[string]struct {
		wl   Workload
		want string
	}{
		"bad workload name":     {container(ContainerSpec{Name: "Web", Secrets: one}), "lowercase"},
		"bad secret name":       {container(ContainerSpec{Name: "web", Secrets: []ServiceSecret{{Name: "../x"}}}), "invalid secret name"},
		"bad scope":             {container(ContainerSpec{Name: "web", Secrets: []ServiceSecret{{Name: "A", Scope: "all"}}}), "unknown scope"},
		"declared twice":        {container(ContainerSpec{Name: "web", Secrets: []ServiceSecret{{Name: "A"}, {Name: "A", Scope: SecretScopeGlobal}}}), "twice"},
		"service on container":  {container(ContainerSpec{Name: "web", Secrets: []ServiceSecret{{Service: "x", Name: "A"}}}), "no services"},
		"stack without service": {stack(ComposeStackSpec{Name: "shop", Secrets: one}), "needs a service"},
		"named owner":           {container(ContainerSpec{Name: "web", Secrets: one, SecretOwners: map[string]string{"": "nginx"}}), "numeric"},
		"owner, no secrets":     {container(ContainerSpec{Name: "web", SecretOwners: map[string]string{"": "1"}}), "declares no secrets"},
		"old secret volume":     {container(ContainerSpec{Name: "web", Secrets: one, Volumes: []VolumeMount{{Type: VolumeTypeSecret, Source: "k"}}}), "clashes"},
		"old stack mount":       {stack(ComposeStackSpec{Name: "shop", ComposeYAML: "services: {api: {image: a}}", Secrets: []ServiceSecret{{Service: "api", Name: "A"}}, SecretMounts: []ComposeSecretMount{{Service: "api", SecretName: "k"}}}), "clashes"},
	} {
		if err := ValidateWorkloadSecrets(tc.wl); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestParseSecretOwner(t *testing.T) {
	if u, g, err := ParseSecretOwner("1000"); err != nil || u != 1000 || g != 1000 {
		t.Errorf("got %d:%d %v", u, g, err)
	}
	if u, g, err := ParseSecretOwner("101:0"); err != nil || u != 101 || g != 0 {
		t.Errorf("got %d:%d %v", u, g, err)
	}
	for _, bad := range []string{"", "-1", "1:", "a:b", "1:2:3"} {
		if _, _, err := ParseSecretOwner(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestWorkloadSecretsReady(t *testing.T) {
	ca := selfSignedPEM(t, "ca", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	ok := OpenBaoConfig{Address: "https://10.0.0.5:8200"}
	if err := ok.WorkloadSecretsReady(ca); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		cfg OpenBaoConfig
		ca  string
	}{
		"unconfigured": {OpenBaoConfig{}, ca},
		"plain http":   {OpenBaoConfig{Address: "http://10.0.0.5:8200"}, ca},
		"skip verify":  {OpenBaoConfig{Address: ok.Address, InsecureSkipVerify: true}, ca},
		"loopback":     {OpenBaoConfig{Address: "https://127.0.0.1:8200"}, ca},
		"localhost":    {OpenBaoConfig{Address: "https://localhost:8200"}, ca},
		"localhost.":   {OpenBaoConfig{Address: "https://LocalHost.:8200"}, ca},
		"ipv6 loop":    {OpenBaoConfig{Address: "https://[::1]:8200"}, ca},
		"no ca":        {ok, ""},
	} {
		if tc.cfg.WorkloadSecretsReady(tc.ca) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
