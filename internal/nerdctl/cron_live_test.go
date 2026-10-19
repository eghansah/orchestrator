//go:build live

package nerdctl

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveCronTimeoutRemovesContainer runs against a real rootless nerdctl:
//
//	go test -tags live -run Live ./internal/nerdctl/
//
// It uses the scratch namespace $NERDCTL_LIVE_NAMESPACE (default
// orchestrator-cron-timeout-live), which must already hold
// $NERDCTL_LIVE_IMAGE (default alpine:latest). Killing the nerdctl client on
// timeout leaves its --rm container running, so RunCronJob must remove it.
func TestLiveCronTimeoutRemovesContainer(t *testing.T) {
	ns := envOr("NERDCTL_LIVE_NAMESPACE", "orchestrator-cron-timeout-live")
	image := envOr("NERDCTL_LIVE_IMAGE", "alpine:latest")
	c, err := NewClient("", ns, "", t.TempDir(), "", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, _, _, timedOut, err := c.RunCronJob(context.Background(), "livetimeout", image, []string{"sleep", "120"}, nil, nil, false, "", 5*time.Second)
	if err != nil || !timedOut || code != -1 {
		t.Fatalf("code=%d timedOut=%v err=%v; want -1, true, nil", code, timedOut, err)
	}
	out, err := c.run(context.Background(), "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "cron-livetimeout") {
		t.Fatalf("timed-out cron container still present:\n%s", out)
	}

	code, tail, _, timedOut, err := c.RunCronJob(context.Background(), "liveexit", image, []string{"sh", "-c", "echo out; echo err >&2; exit 7"}, nil, nil, false, "", 60*time.Second)
	if err != nil || timedOut || code != 7 || !strings.Contains(tail, "out") || !strings.Contains(tail, "err") {
		t.Fatalf("code=%d tail=%q timedOut=%v err=%v; want 7 with both streams", code, tail, timedOut, err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
