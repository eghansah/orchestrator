package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecAwaitingPort(t *testing.T) {
	oldTimeout, oldInterval := portWaitTimeout, portWaitInterval
	t.Cleanup(func() { portWaitTimeout, portWaitInterval = oldTimeout, oldInterval })
	portWaitInterval = time.Millisecond

	// fake fails with message until it has been called `failures` times.
	fake := func(message string, failures string) (*Client, string) {
		dir := t.TempDir()
		count := filepath.Join(dir, "count")
		script := `#!/bin/sh
echo x >> "` + count + `"
[ "$(wc -l < "` + count + `")" -gt ` + failures + ` ] || { echo "` + message + `" >&2; exit 1; }
`
		bin := filepath.Join(dir, "nerdctl")
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return &Client{binary: bin, namespace: "test"}, count
	}
	const busy = "bind for 127.0.0.1:30009 failed: port is already allocated"

	for _, tc := range []struct {
		name, message, failures string
		timeout                 time.Duration
		wantCalls               int // 0: not checked
		wantErr                 bool
	}{
		{"port freed", busy, "2", time.Minute, 3, false},
		{"other error", "no such image", "2", time.Minute, 1, true},
		{"port never freed", busy, "100000", 50 * time.Millisecond, 0, true},
	} {
		portWaitTimeout = tc.timeout
		c, count := fake(tc.message, tc.failures)
		_, err := c.execAwaitingPort(context.Background(), false, "", "run")
		if (err != nil) != tc.wantErr || (err != nil && !strings.Contains(err.Error(), tc.message)) {
			t.Errorf("%s: err = %v", tc.name, err)
		}
		got, _ := os.ReadFile(count)
		if n := strings.Count(string(got), "x"); tc.wantCalls != 0 && n != tc.wantCalls {
			t.Errorf("%s: calls = %d, want %d", tc.name, n, tc.wantCalls)
		}
	}
}
