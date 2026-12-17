package nerdctl

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// A release whose image cannot be fetched must leave the old container alone.
func TestPinnedImageIsPulledBeforeReplacing(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	spec := types.ContainerSpec{Name: "web", Image: "example.com/app@sha256:" + strings.Repeat("a", 64)}
	for _, fails := range []bool{false, true} {
		bin, log := fakeInspectNerdctl(t, "wl", "old", true)
		if fails {
			script, err := os.ReadFile(bin)
			if err != nil {
				t.Fatal(err)
			}
			broken := strings.Replace(string(script), "case \" $* \" in\n", "case \" $* \" in\n  *\" pull \"*) echo 'manifest unknown' >&2; exit 1 ;;\n", 1)
			if err := os.WriteFile(bin, []byte(broken), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
		err := c.RunContainer(context.Background(), "wl", "new", spec, nil, "", nil)
		got := calls(t, log)
		pull, remove := strings.Index(got, " pull --quiet "), strings.Index(got, " rm -- web")
		if fails {
			if err == nil || !strings.Contains(err.Error(), "manifest unknown") || remove >= 0 {
				t.Errorf("failed pull: %v; calls:\n%s", err, got)
			}
		} else if err != nil || pull < 0 || remove < pull {
			t.Errorf("good pull: %v; calls:\n%s", err, got)
		}
	}
}
