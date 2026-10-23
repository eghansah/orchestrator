package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
)

// ServeConfig runs the standard-port gateway resolver from the same atomically
// replaced config as host proxyd. Polling the path also handles mount startup,
// directory replacement, and missing inotify events. A bad update keeps the
// last good snapshot; disabling DNS explicitly closes the listeners.
// onStatus, when non-nil, receives the listener state on every poll: nil
// while UDP and TCP are both serving, otherwise why not.
func ServeConfig(ctx context.Context, addr, path string, onStatus func(error)) {
	report := func(err error) {
		if onStatus != nil {
			onStatus(err)
		}
	}
	var server *Server
	defer func() {
		if server != nil {
			server.Close()
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var failed bool
	for {
		var cfg proxycfg.Config
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &cfg)
		}
		if err == nil && cfg.DNSAddr != "" {
			var port string
			_, port, err = net.SplitHostPort(cfg.DNSAddr)
			if err == nil {
				cfg.DNSUpstream = net.JoinHostPort(cfg.DataIP, port)
			}
		}
		if err != nil {
			if !failed {
				slog.Warn("gateway DNS config load failed; retaining previous snapshot", "err", err)
			}
			failed = true
			if server == nil {
				report(fmt.Errorf("config not loaded: %w", err))
			} else {
				report(server.Err())
			}
		} else {
			failed = false
			if cfg.DNSAddr == "" {
				if server != nil {
					server.Close()
					server = nil
				}
			} else if server == nil {
				server = Start(addr, cfg)
			} else {
				server.Update(cfg)
			}
			if server == nil {
				report(errors.New("DNS disabled by configuration"))
			} else {
				report(server.Err())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
