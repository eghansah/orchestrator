//go:build live

package nerdctl

import (
	"context"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// TestLiveRunContainerReusesUnchangedSpec runs against a real rootless nerdctl:
//
//	go test -tags live -run LiveRunContainer ./internal/nerdctl/
//
// It uses the scratch namespace $NERDCTL_LIVE_NAMESPACE (default
// orchestrator-spechash-live), which must already hold $NERDCTL_LIVE_IMAGE
// (default alpine:latest).
func TestLiveRunContainerReusesUnchangedSpec(t *testing.T) {
	ns := envOr("NERDCTL_LIVE_NAMESPACE", "orchestrator-spechash-live")
	image := envOr("NERDCTL_LIVE_IMAGE", "alpine:latest")
	c, err := NewClient("", ns, "", t.TempDir(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	spec := types.ContainerSpec{Name: "livehash", Image: image, Command: []string{"sleep", "600"}}
	t.Cleanup(func() { _ = c.RemoveContainer(context.Background(), spec.Name) })

	id := func() (string, bool) {
		t.Helper()
		r, err := c.InspectContainer(ctx, spec.Name)
		if err != nil {
			t.Fatal(err)
		}
		return r.ID, r.State.Running
	}
	place := func(hash string) {
		t.Helper()
		if err := c.RunContainer(ctx, "wl-live", hash, spec, nil, "", nil); err != nil {
			t.Fatal(err)
		}
	}

	place("h1")
	first, _ := id()
	place("h1")
	if got, running := id(); got != first || !running {
		t.Fatalf("same hash, running: id %s→%s running=%v; want unchanged and running", first, got, running)
	}
	if err := c.StopContainer(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	place("h1")
	if got, running := id(); got != first || !running {
		t.Fatalf("same hash, stopped: id %s→%s running=%v; want started in place", first, got, running)
	}
	place("h2")
	if got, running := id(); got == first || !running {
		t.Fatalf("new hash: id stayed %s (running=%v); want a new running container", got, running)
	}
}
