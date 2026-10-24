//go:build live

package nerdctl

import (
	"context"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// TestLiveStackStateAndTeardown runs against a real rootless nerdctl:
//
//	go test -tags live -run LiveStack ./internal/nerdctl/
//
// It uses the scratch namespace $NERDCTL_LIVE_NAMESPACE (default
// orchestrator-stack-live), which must already hold $NERDCTL_LIVE_IMAGE
// (default alpine:latest). It checks that ComposePS reports exited services
// with their exit codes, that a re-run of ComposeUp recreates a deleted
// service, and that ComposeDown is idempotent.
func TestLiveStackStateAndTeardown(t *testing.T) {
	ns := envOr("NERDCTL_LIVE_NAMESPACE", "orchestrator-stack-live")
	image := envOr("NERDCTL_LIVE_IMAGE", "alpine:latest")
	c, err := NewClient("", ns, "", t.TempDir(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spec := types.ComposeStackSpec{Name: "livestk", ComposeYAML: `services:
  up:
    image: ` + image + `
    command: ["sleep", "600"]
    pull_policy: never
  crash:
    image: ` + image + `
    command: ["sh", "-c", "exit 2"]
    pull_policy: never
`}
	t.Cleanup(func() { _ = c.ComposeDown(context.Background(), spec.Name) })
	if err := c.ComposeUp(ctx, "wl-live", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}

	byService := func() map[string]types.ActualContainer {
		t.Helper()
		svcs, err := c.ComposePS(ctx, spec.Name)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]types.ActualContainer{}
		for _, s := range svcs {
			m[s.ComposeService] = s
		}
		return m
	}
	waitExited := func() map[string]types.ActualContainer {
		for range 20 {
			if m := byService(); m["crash"].State == types.StateExited {
				return m
			}
			_, _ = c.run(ctx, "wait", "livestk-crash-1")
		}
		return byService()
	}
	m := waitExited()
	if m["up"].State != types.StateRunning || m["crash"].State != types.StateExited || m["crash"].ExitCode != 2 {
		t.Fatalf("services = %+v", m)
	}

	if _, err := c.run(ctx, "rm", "-f", m["up"].Name); err != nil {
		t.Fatal(err)
	}
	if _, ok := byService()["up"]; ok {
		t.Fatal("deleted service still reported")
	}
	if err := c.ComposeUp(ctx, "wl-live", spec, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := byService()["up"]; got.State != types.StateRunning {
		t.Fatalf("after re-up, up = %+v", got)
	}

	all, err := c.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ac := range all {
		if ac.ComposeService == "up" && ac.State != types.StateRunning {
			t.Errorf("ListContainers state for %s = %q (status %q)", ac.Name, ac.State, ac.Status)
		}
	}

	if err := c.ComposeDown(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	if err := c.ComposeDown(ctx, spec.Name); err != nil {
		t.Fatalf("second ComposeDown: %v", err)
	}
	if svcs, _ := c.ComposePS(ctx, spec.Name); len(svcs) != 0 {
		t.Fatalf("services after down: %+v", svcs)
	}
}
