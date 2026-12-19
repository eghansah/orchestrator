//go:build live

package nerdctl

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// TestLiveSvcLocalResolvesFromManagedContainers runs against a real rootless
// nerdctl:
//
//	go test -tags live -run LiveSvcLocal ./internal/nerdctl/
//
// It uses the scratch namespace $NERDCTL_LIVE_NAMESPACE (default
// orchestrator-dns-live), which must already hold $NERDCTL_LIVE_IMAGE (default
// alpine:latest), and needs the go toolchain to build two static helpers.
//
// A DNS server in a container owns one name in a zone ("db.svc.test") that the
// host's own resolver answers with NXDOMAIN. Rootless nerdctl lists
// rootlesskit's resolver (10.0.2.1) before any --dns, so a Go client that
// starts with the stock resolv.conf fails with "no such host". The test proves
// that, then proves each managed path (run, compose up, restart, and the poll
// that repairs older containers) lets the same client resolve and connect.
func TestLiveSvcLocalResolvesFromManagedContainers(t *testing.T) {
	ns := envOr("NERDCTL_LIVE_NAMESPACE", "orchestrator-dns-live")
	image := envOr("NERDCTL_LIVE_IMAGE", "alpine:latest")
	const name, answer = "db.svc.test", "10.99.99.99"
	ctx := context.Background()

	bin := t.TempDir()
	for _, h := range []string{"dnsd", "probe"} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(bin, h), "./testdata/dnslive/"+h)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", h, err, out)
		}
	}

	raw, err := NewClient("", ns, "", t.TempDir(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	nerd := func(args ...string) string {
		t.Helper()
		out, err := raw.run(ctx, args...)
		if err != nil {
			t.Fatalf("nerdctl %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		for _, n := range []string{"dnslive-dns", "dnslive-old", "dnslive-new"} {
			_, _ = raw.run(context.Background(), "rm", "-f", n)
		}
		_ = raw.ComposeDown(context.Background(), "dnslive")
	})

	nerd("run", "-d", "--name", "dnslive-dns", "-v", filepath.Join(bin, "dnsd")+":/dnsd:ro",
		"-e", "NAME="+name, "-e", "ANSWER="+answer, image, "/dnsd")
	dnsIP := nerd("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", "dnslive-dns")
	if dnsIP == "" {
		t.Fatal("DNS server container has no address")
	}

	// probe returns the helper's result line, "OK <ip>" or "ERR <reason>".
	// A failing exec carries its output in the error text.
	probe := func(container string) string {
		out, err := raw.run(ctx, "exec", container, "/probe", name)
		text := string(out)
		if err != nil {
			text = err.Error()
		}
		result := ""
		for _, l := range strings.Split(text, "\n") {
			if _, rest, ok := strings.Cut(l, "exit status 1: "); ok {
				l = rest
			}
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "OK ") || strings.HasPrefix(l, "ERR ") {
				result = l
			}
		}
		return result
	}
	eventually := func(container string) string {
		var got string
		for i := 0; i < 20; i++ {
			if got = probe(container); strings.HasPrefix(got, "OK") {
				return got
			}
			time.Sleep(250 * time.Millisecond)
		}
		conf, _ := raw.run(ctx, "exec", container, "cat", "/etc/resolv.conf")
		t.Logf("%s still fails; its /etc/resolv.conf:\n%s", container, conf)
		return got
	}

	// The issue: a container started the way the orchestrator used to start it.
	nerd("run", "-d", "--name", "dnslive-old", "--dns", dnsIP, "-v", filepath.Join(bin, "probe")+":/probe:ro", image, "sleep", "600")
	if got := probe("dnslive-old"); !strings.Contains(got, "no such host") {
		t.Skipf("this host's resolver does not answer NXDOMAIN for %s, so the failure cannot be reproduced here (got %q)", name, got)
	}

	// The node's client, with the resolver on port 53 as the mesh gateway is.
	c, err := NewClient("", ns, "", t.TempDir(), dnsIP, 53)
	if err != nil {
		t.Fatal(err)
	}
	probeMount := []types.VolumeMount{{Source: filepath.Join(bin, "probe"), Target: "/probe", ReadOnly: true}}

	// 1. A container the orchestrator places resolves at once.
	spec := types.ContainerSpec{Name: "dnslive-new", Image: image, Command: []string{"sleep", "600"}, Volumes: probeMount}
	if err := c.RunContainer(ctx, "wl-live-new", "", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := probe("dnslive-new"); got != "OK "+answer {
		t.Fatalf("placed container: %q", got)
	}

	// 2. ...and still resolves after a restart.
	nerd("restart", "dnslive-new")
	if got := eventually("dnslive-new"); got != "OK "+answer {
		t.Fatalf("after restart: %q", got)
	}

	// 3. A compose service resolves.
	stack := types.ComposeStackSpec{Name: "dnslive", ComposeYAML: "services:\n  app:\n    image: " + image + "\n    pull_policy: never\n" +
		"    command: [\"sleep\", \"600\"]\n    volumes:\n      - " + filepath.Join(bin, "probe") + ":/probe:ro\n" +
		// The test's DNS server is on the default bridge; in production the
		// mesh network gives every service a route to the gateway.
		"networks:\n  default:\n    name: bridge\n    external: true\n"}
	if err := c.ComposeUp(ctx, "wl-live-stack", stack, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	app := strings.Fields(nerd("ps", "--format", "{{.Names}}", "--filter", "label=com.docker.compose.project=dnslive"))
	if len(app) != 1 {
		t.Fatalf("stack containers = %v", app)
	}
	if got := eventually(app[0]); got != "OK "+answer {
		t.Fatalf("compose service: %q", got)
	}

	// 4. The poll repairs a container placed before the fix existed.
	// Only containers the orchestrator labelled are touched, so adopt the old
	// one the way a pre-fix placement would have looked.
	nerd("rm", "-f", "dnslive-old")
	nerd("run", "-d", "--name", "dnslive-old", "--label", workloadIDLabel+"=wl-live-old", "--dns", dnsIP,
		"-v", filepath.Join(bin, "probe")+":/probe:ro", image, "sleep", "600")
	if got := probe("dnslive-old"); !strings.Contains(got, "no such host") {
		t.Fatalf("expected the unrepaired container to fail, got %q", got)
	}
	c.SetMeshNetwork("bridge") // the poll inspects containers only on a node with a mesh network
	if _, err := c.ListContainers(ctx); err != nil {
		t.Fatal(err)
	}
	if got := eventually("dnslive-old"); got != "OK "+answer {
		t.Fatalf("after the poll repair: %q", got)
	}
}
