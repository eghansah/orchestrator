package types

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestImageRegistryKey(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/me/app:1":              "ghcr.io",
		"GHCR.io/me/app":                "ghcr.io",
		"registry.example.com:5000/a/b": "registry.example.com:5000",
		"localhost/app":                 "localhost",
		"nginx":                         "docker.io",
		"nginx:1.27":                    "docker.io",
		"library/nginx":                 "docker.io",
		"me/app:1":                      "docker.io",
		"docker.io/me/app":              "docker.io",
		"registry-1.docker.io/me/app":   "docker.io",
	} {
		if got := ImageRegistryKey(image); got != want {
			t.Errorf("ImageRegistryKey(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestLoginsForImagesSendsOnlyWhatIsNeeded(t *testing.T) {
	regs := []Registry{
		{URL: "https://ghcr.io", Username: "gh", Password: "ghpw"},
		{URL: "https://registry.other.example", Username: "o", Password: "opw"}, // no image uses it
		{URL: "https://docker.io", Username: "hub", Password: "hubpw"},
		{URL: "https://anon.example"}, // no username
	}
	got := LoginsForImages([]string{"ghcr.io/me/app:1", "nginx", "anon.example/x"}, regs)
	want := []RegistryLogin{
		{Host: "docker.io", Username: "hub", Password: "hubpw"},
		{Host: "ghcr.io", Username: "gh", Password: "ghpw"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := LoginsForImages([]string{"public.example/x"}, regs); len(got) != 0 {
		t.Errorf("an image from an unknown registry must get no login, got %v", got)
	}
}

func TestWorkloadImages(t *testing.T) {
	c := Workload{Container: &ContainerSpec{Image: "ghcr.io/a:1"}}
	if got := WorkloadImages(c); !reflect.DeepEqual(got, []string{"ghcr.io/a:1"}) {
		t.Errorf("container: %v", got)
	}
	s := Workload{Stack: &ComposeStackSpec{ComposeYAML: "services:\n  a:\n    image: ghcr.io/a:1\n  b:\n    build: .\n  c:\n    image: ${IMG}\n"}}
	if got := WorkloadImages(s); !reflect.DeepEqual(got, []string{"ghcr.io/a:1"}) {
		t.Errorf("stack must list only fixed images: %v", got)
	}
}

func TestRegistryLoginsAreNotPersistedWithTheWorkload(t *testing.T) {
	w := Workload{RegistryLogins: []RegistryLogin{{Host: "ghcr.io", Username: "me", Password: "secret-pw"}}}
	// They cross the wire to the node...
	if got := WorkloadFromProto(WorkloadToProto(w)).RegistryLogins; len(got) != 1 || got[0].Password != "secret-pw" {
		t.Errorf("logins lost on the wire: %v", got)
	}
	// ...but are never written to the cluster state.
	if raw := mustJSON(t, w); contains(raw, "secret-pw") {
		t.Errorf("a login was serialised into the stored workload: %s", raw)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
