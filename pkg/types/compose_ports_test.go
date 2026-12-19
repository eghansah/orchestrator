package types

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestComposePortsInlineAndBlockAreEquivalent(t *testing.T) {
	inline := "services:\n  db:\n    image: postgres\n    ports: [\"5432\"]\n"
	block := "services:\n  db:\n    image: postgres\n    ports:\n      - \"5432\"\n"
	for name, src := range map[string]string{"inline": inline, "block": block} {
		got, problems, err := ComposePorts(src)
		if err != nil || len(problems) != 0 {
			t.Fatalf("%s: err=%v problems=%v", name, err, problems)
		}
		if len(got) != 1 || got[0].Service != "db" || got[0].ContainerPort != 5432 || got[0].Protocol != "tcp" {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

func TestComposePortsForms(t *testing.T) {
	src := `services:
  web:
    ports: ["8080:80", "443:443/tcp", 9000, "127.0.0.1:3000:3000", "[::1]:8081:81"]
  dns:
    ports:
      - "53:53/UDP"
      - target: 5353
        published: 5353
        protocol: udp
      - target: 8080
`
	got, problems, err := ComposePorts(src)
	if err != nil || len(problems) != 0 {
		t.Fatalf("err=%v problems=%v", err, problems)
	}
	want := []ComposePort{
		{"web", 80, "tcp"}, {"web", 443, "tcp"}, {"web", 9000, "tcp"}, {"web", 3000, "tcp"}, {"web", 81, "tcp"},
		{"dns", 53, "udp"}, {"dns", 5353, "udp"}, {"dns", 8080, "tcp"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// List items elsewhere in a service are not ports.
func TestComposePortsIgnoresOtherLists(t *testing.T) {
	src := `services:
  app:
    command:
      - "8080"
    volumes:
      - "80:80"
    ports:
      - "9090"
`
	got, _, _ := ComposePorts(src)
	if len(got) != 1 || got[0].ContainerPort != 9090 {
		t.Fatalf("got %+v", got)
	}
}

func TestValidateComposePortsRejectsUnsupported(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"container range": {"services:\n  a:\n    ports: [\"8000-8010\"]\n", "ranges"},
		"variable":        {"services:\n  a:\n    ports: [\"${PORT}:80\"]\n", "variables"},
		"protocol":        {"services:\n  a:\n    ports: [\"80/icmp\"]\n", "protocol"},
		"no target":       {"services:\n  a:\n    ports:\n      - published: 80\n", "target"},
		"too big":         {"services:\n  a:\n    ports: [\"70000\"]\n", "1 to 65535"},
		"not a list":      {"services:\n  a:\n    ports: \"80\"\n", "must be a list"},
		"alias":           {"x: &p [\"80\"]\nservices:\n  a:\n    ports: *p\n", "alias"},
		"bad yaml":        {"services: [", "not valid YAML"},
	}
	for name, c := range cases {
		err := ValidateComposePorts(c.yaml)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
	}
	// The message names the service and the entry so it can be acted on.
	err := ValidateComposePorts("services:\n  api:\n    ports: [\"8000-8010\"]\n")
	if err == nil || !strings.Contains(err.Error(), `service "api"`) || !strings.Contains(err.Error(), "8000-8010") {
		t.Errorf("message not actionable: %v", err)
	}
}

func TestValidateComposePortsAcceptsCommonFiles(t *testing.T) {
	for _, src := range []string{
		"", "services:\n  a:\n    image: x\n",
		"services:\n  a:\n    ports: [\"80\", \"8443:443\", \"53:53/udp\", \"8000-8010:80\"]\n",
		"services:\n  a:\n    ports:\n      - target: 80\n        published: 8080\n",
	} {
		if err := ValidateComposePorts(src); err != nil {
			t.Errorf("rejected %q: %v", src, err)
		}
	}
}

func TestRewriteComposePortsInlineLongFormAndComments(t *testing.T) {
	src := `# stack
services:
  db:
    image: postgres # keep
    ports: ["5432"]
  dns:
    ports:
      - target: 53
        protocol: udp
`
	n := 0
	out := RewriteComposePorts(src, func(p ComposePort) (string, bool) {
		n++
		return fmt.Sprintf("127.0.0.1:%d0000:%d/%s", n, p.ContainerPort, p.Protocol), true
	})
	var doc struct {
		Services map[string]struct {
			Ports []string `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("output is not valid YAML: %v\n%s", err, out)
	}
	if got := doc.Services["db"].Ports; len(got) != 1 || got[0] != "127.0.0.1:10000:5432/tcp" {
		t.Errorf("db ports = %v\n%s", got, out)
	}
	if got := doc.Services["dns"].Ports; len(got) != 1 || got[0] != "127.0.0.1:20000:53/udp" {
		t.Errorf("dns ports = %v\n%s", got, out)
	}
	if !strings.Contains(out, "# stack") || !strings.Contains(out, "# keep") {
		t.Errorf("comments lost:\n%s", out)
	}
}

func TestRewriteComposePortsUnchangedWhenNothingBinds(t *testing.T) {
	src := "services:\n  a:\n    ports: [\"80\"]\n"
	if got := RewriteComposePorts(src, func(ComposePort) (string, bool) { return "", false }); got != src {
		t.Errorf("changed: %q", got)
	}
	if got := RewriteComposePorts("services: [", func(ComposePort) (string, bool) { return "x", true }); got != "services: [" {
		t.Errorf("unparseable YAML changed: %q", got)
	}
}
