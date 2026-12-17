package nerdctl

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

const portBusyMessage = "port is already allocated"

var (
	portWaitTimeout  = 30 * time.Second
	portWaitInterval = time.Second
)

// execAwaitingPort is exec for commands that publish host ports. A node can
// still count a port as used for a short while after the container holding it
// is gone, and a redeploy gets that same port straight back, so nerdctl's
// refusal is retried for up to portWaitTimeout before being returned.
func (c *Client) execAwaitingPort(ctx context.Context, insecure bool, hostsDir string, args ...string) ([]byte, error) {
	deadline := time.Now().Add(portWaitTimeout)
	for {
		out, err := c.exec(ctx, insecure, hostsDir, args...)
		if err == nil || !strings.Contains(err.Error(), portBusyMessage) || time.Now().After(deadline) {
			return out, err
		}
		slog.Warn("nerdctl: host port still allocated, retrying", "err", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(portWaitInterval):
		}
	}
}
