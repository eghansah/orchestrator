package nerdctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestStableAddress(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("rootless only")
	}
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	host := filepath.Join(dir, "containerd", "containerd.sock")
	if got := stableAddress(host); got != host {
		t.Fatalf("without rootlesskit: got %s", got)
	}
	state := filepath.Join(dir, "containerd-rootless")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "child_pid"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{host, "unix://" + host} {
		if got := stableAddress(in); got != rootlessSocket {
			t.Fatalf("%s: got %s", in, got)
		}
	}
	if got := stableAddress("/srv/other.sock"); got != "/srv/other.sock" {
		t.Fatalf("custom address changed to %s", got)
	}
	// What nerdctl itself uses when no address is given.
	if got := addressHash(rootlessSocket); got != "1935db59" {
		t.Fatalf("hash = %s", got)
	}
}

// The state an upgrade finds: data under a root named after a random path.
func TestUpgradeDoesNotStartOnEmptyVolume(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("NERDCTL_TOML", "")
	root := filepath.Join(data, "nerdctl")
	volume := func(store, name string, files ...string) string {
		dir := filepath.Join(root, store, "volumes", "ns", name)
		if err := os.MkdirAll(filepath.Join(dir, "_data"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, "_data", f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	current := addressHash(rootlessSocket)
	old := volume("aaaaaaaa", "db_data", "PG_VERSION")
	volume(current, "db_data") // created empty under the new root
	volume("aaaaaaaa", "unused")
	volume("aaaaaaaa", "split", "x")
	volume(current, "split", "y")
	volume("aaaaaaaa", fmt.Sprintf("%064x", 1), "anonymous")

	c := &Client{address: rootlessSocket, namespace: "ns"}
	got, err := c.StrandedVolumes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "db_data" || !got[0].Missing || got[1].Name != "split" || got[1].Missing {
		t.Fatalf("got %+v", got)
	}
	err = c.checkVolumes(composeVolumes("db", "volumes:\n  data:\n"))
	if err == nil || !strings.Contains(err.Error(), old) {
		t.Fatalf("want a refusal naming %s, got %v", old, err)
	}
	if err := c.checkVolumes([]string{"split", "new"}); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeNames(t *testing.T) {
	got := composeVolumes("app", "volumes:\n  a:\n  b: {name: fixed}\n  c: {external: true}\n")
	slices.Sort(got)
	if want := []string{"app_a", "c", "fixed"}; !slices.Equal(got, want) {
		t.Fatalf("compose: %v", got)
	}
	spec := types.ContainerSpec{Volumes: []types.VolumeMount{{Source: "data", Target: "/d"}, {Source: "/host", Target: "/h"}}}
	if got := namedVolumes(spec); !slices.Equal(got, []string{"data"}) {
		t.Fatalf("container: %v", got)
	}
}

// Turning mTLS on removes a container to place it behind a proxy. It must not
// when the new one would be refused.
func TestProtectionKeepsContainerWithStrandedVolume(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("NERDCTL_TOML", "")
	old := filepath.Join(data, "nerdctl", "aaaaaaaa", "volumes", "ns", "db_data", "_data")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "PG_VERSION"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := newVolumeRuntime(t, `[{"Id":"x","State":{"Running":true},"Mounts":[{"Type":"volume","Name":"db_data"}]}]`)
	c := &Client{binary: r.bin, namespace: "ns", address: rootlessSocket}
	if err := c.RemoveForProtection(context.Background(), "db"); err == nil || !strings.Contains(err.Error(), "db_data") {
		t.Fatalf("want a refusal, got %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(r.dir, "calls.log"))
	if strings.Contains(string(calls), "stop -- db") || strings.Contains(string(calls), "rm -- db") {
		t.Fatalf("container was removed:\n%s", calls)
	}
}

// Turning mTLS on or off creates the application again, and a new container
// gets a new anonymous volume. One that has an anonymous volume is kept.
func TestProtectionKeepsContainerWithAnonymousVolume(t *testing.T) {
	for _, tc := range []struct {
		name, labels string
		remove       func(*Client) error
	}{
		{"on", `{}`, func(c *Client) error { return c.RemoveForProtection(context.Background(), "db") }},
		{"off", `{"` + MTLSLabel + `":"1"}`, func(c *Client) error { return c.RemoveProtected(context.Background(), "db") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolumeRuntime(t, `[{"Id":"x","State":{"Running":true},"Config":{"Labels":`+tc.labels+
				`},"Mounts":[{"Type":"volume","Name":"`+anonA+`"}]}]`, anonA)
			c := &Client{binary: r.bin, namespace: "ns"}
			if err := tc.remove(c); err == nil || !strings.Contains(err.Error(), anonA) {
				t.Fatalf("want a refusal, got %v", err)
			}
			calls, _ := os.ReadFile(filepath.Join(r.dir, "calls.log"))
			if strings.Contains(string(calls), "stop -- db") || strings.Contains(string(calls), "rm -- db") {
				t.Fatalf("container was removed:\n%s", calls)
			}
		})
	}
}
