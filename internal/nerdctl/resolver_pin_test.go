package nerdctl

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestPinNameserver(t *testing.T) {
	const gw = "100.64.1.1"
	cases := map[string]struct {
		in, want string
		changed  bool
	}{
		"rootless default": {
			"search svc.local mesh\nnameserver 10.0.2.1\nnameserver 192.168.1.1\n",
			"search svc.local mesh\nnameserver 100.64.1.1\nnameserver 10.0.2.1\nnameserver 192.168.1.1\n", true},
		"already first": {
			"nameserver 100.64.1.1\nnameserver 10.0.2.1\n", "nameserver 100.64.1.1\nnameserver 10.0.2.1\n", false},
		"present but second is moved, not duplicated": {
			"nameserver 10.0.2.1\nnameserver 100.64.1.1\n", "nameserver 100.64.1.1\nnameserver 10.0.2.1\n", true},
		"options kept": {
			"options ndots:2\nnameserver 10.0.2.1\n", "options ndots:2\nnameserver 100.64.1.1\nnameserver 10.0.2.1\n", true},
		"no nameserver lines": {"search a\n", "search a\nnameserver 100.64.1.1\n", true},
		"empty":               {"", "nameserver 100.64.1.1\n", true},
	}
	for name, c := range cases {
		got, changed := pinNameserver(c.in, gw)
		if got != c.want || changed != c.changed {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", name, got, changed, c.want, c.changed)
		}
		// Idempotent: a second pass changes nothing.
		if again, ch := pinNameserver(got, gw); ch || again != got {
			t.Errorf("%s: second pass changed %q -> %q", name, got, again)
		}
	}
}

func TestParseResolvConf(t *testing.T) {
	rc := ParseResolvConf("# c\nsearch svc.local mesh\nnameserver 1.1.1.1\noptions ndots:1\nnameserver 8.8.8.8\n")
	if !slices.Equal(rc.Nameservers, []string{"1.1.1.1", "8.8.8.8"}) || !slices.Equal(rc.Search, []string{"svc.local", "mesh"}) {
		t.Fatalf("%+v", rc)
	}
}

func TestPinResolvConfFileKeepsInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(path, []byte("nameserver 10.0.2.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	if changed, err := pinResolvConfFile(path, "100.64.1.1"); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("file was replaced; the container's bind mount would keep the old content")
	}
	if changed, _ := pinResolvConfFile(path, "100.64.1.1"); changed {
		t.Error("second pin rewrote an already-pinned file")
	}
}

// fakeNerdctl answers `inspect` and `ps` from files next to it, and succeeds
// for everything else.
func fakeResolverNerdctl(t *testing.T, inspect []map[string]any, psNames string) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	data, _ := json.Marshal(inspect)
	if err := os.WriteFile(filepath.Join(dir, "inspect.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ps.txt"), []byte(psNames), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
d=$(dirname "$0")
for a in "$@"; do
  case "$a" in
    inspect) cat "$d/inspect.json"; exit 0;;
    '{{.Names}}') cat "$d/ps.txt"; exit 0;;
  esac
done
exit 0
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Client{binary: bin, dataDir: dir, dnsIP: "100.64.1.1", dnsPort: 53}, dir
}

func inspectEntry(name, resolv string, labels map[string]string) map[string]any {
	return map[string]any{
		"Id": name + "-id", "Name": "/" + name, "ResolvConfPath": resolv,
		"State":  map[string]any{"Running": true, "Status": "running"},
		"Config": map[string]any{"Labels": labels},
	}
}

func writeResolv(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name+".resolv.conf")
	if err := os.WriteFile(p, []byte("search svc.local mesh\nnameserver 10.0.2.1\nnameserver 192.168.1.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func firstNameserver(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ns := ParseResolvConf(string(b)).Nameservers
	if len(ns) == 0 {
		return ""
	}
	return ns[0]
}

func TestRunContainerPutsGatewayResolverFirst(t *testing.T) {
	dir := t.TempDir()
	resolv := writeResolv(t, dir, "web")
	c, _ := fakeResolverNerdctl(t, []map[string]any{inspectEntry("web", resolv, map[string]string{workloadIDLabel: "wl-web"})}, "")
	spec := types.ContainerSpec{Name: "web", Image: "alpine"}
	if err := c.RunContainer(context.Background(), "wl-web", "", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := firstNameserver(t, resolv); got != "100.64.1.1" {
		t.Fatalf("first nameserver = %q, want the gateway", got)
	}
	b, _ := os.ReadFile(resolv)
	if !strings.Contains(string(b), "nameserver 10.0.2.1") {
		t.Errorf("fallback nameservers dropped:\n%s", b)
	}
}

func TestComposeUpPutsGatewayResolverFirstOnEveryService(t *testing.T) {
	dir := t.TempDir()
	api, db := writeResolv(t, dir, "api"), writeResolv(t, dir, "db")
	labels := map[string]string{workloadIDLabel: "wl-shop"}
	c, _ := fakeResolverNerdctl(t, []map[string]any{
		inspectEntry("shop-api-1", api, labels), inspectEntry("shop-db-1", db, labels),
	}, "shop-api-1\nshop-db-1\n")
	spec := types.ComposeStackSpec{Name: "shop", ComposeYAML: "services:\n  api: {image: alpine}\n  db: {image: alpine}\n"}
	if err := c.ComposeUp(context.Background(), "wl-shop", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"api": api, "db": db} {
		if got := firstNameserver(t, path); got != "100.64.1.1" {
			t.Errorf("%s: first nameserver = %q", name, got)
		}
	}
}

// The poll repairs containers that were placed before this existed.
func TestListContainersRepairsManagedResolversOnly(t *testing.T) {
	dir := t.TempDir()
	managed, system := writeResolv(t, dir, "managed"), writeResolv(t, dir, "system")
	c, bindir := fakeResolverNerdctl(t, []map[string]any{
		inspectEntry("managed", managed, map[string]string{workloadIDLabel: "wl"}),
		inspectEntry("meshrouterd", system, map[string]string{}),
	}, "")
	// ListContainers reads `ps -a --format {{json .}}`; give it both containers.
	ps := `{"ID":"managed-id","Names":"managed","Status":"Up","Labels":"` + workloadIDLabel + `=wl"}` + "\n" +
		`{"ID":"meshrouterd-id","Names":"meshrouterd","Status":"Up","Labels":""}` + "\n"
	script := `#!/bin/sh
d=$(dirname "$0")
for a in "$@"; do
  case "$a" in
    inspect) cat "$d/inspect.json"; exit 0;;
    '{{json .}}') cat "$d/ps.jsonl"; exit 0;;
  esac
done
exit 0
`
	if err := os.WriteFile(filepath.Join(bindir, "ps.jsonl"), []byte(ps), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c.SetMeshNetwork("mesh0")
	if _, err := c.ListContainers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := firstNameserver(t, managed); got != "100.64.1.1" {
		t.Errorf("managed container not repaired: first = %q", got)
	}
	if got := firstNameserver(t, system); got != "10.0.2.1" {
		t.Errorf("system container was modified: first = %q (meshrouterd is the resolver itself)", got)
	}
}

// A resolver on a port other than 53 cannot be written to resolv.conf, so
// nothing is rewritten.
func TestNoPinWhenResolverIsNotOnPort53(t *testing.T) {
	dir := t.TempDir()
	resolv := writeResolv(t, dir, "web")
	c, _ := fakeResolverNerdctl(t, []map[string]any{inspectEntry("web", resolv, map[string]string{workloadIDLabel: "wl"})}, "")
	c.dnsPort = 5353
	if err := c.RunContainer(context.Background(), "wl", "", types.ContainerSpec{Name: "web", Image: "alpine"}, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := firstNameserver(t, resolv); got != "10.0.2.1" {
		t.Fatalf("resolv.conf changed to %q", got)
	}
	c.dnsIP = ""
	c.dnsPort = 0
	if ip, _ := c.ResolverExpectation(); ip != "" {
		t.Errorf("expectation with DNS off = %q", ip)
	}
}
