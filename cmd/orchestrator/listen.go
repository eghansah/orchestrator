package main

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"
)

// --web-addr, --ingressd-http and --ingressd-https each take a comma-separated
// list of host:port, so that a node can listen on some of its interfaces rather
// than one or all of them.

func splitAddrs(list string) []string {
	var addrs []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a != "" && !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	return addrs
}

var listenRetryMax = 30 * time.Second

// listenAndServe serves one address, retrying until it can be bound: an
// interface such as a VPN's may come up after this process does, and one
// missing address must not stop the others. It returns when serve does, or
// when ctx ends.
func listenAndServe(ctx context.Context, addr string, serve func(net.Listener) error) error {
	wait := min(time.Second, listenRetryMax)
	for {
		l, err := net.Listen("tcp", addr)
		if err == nil {
			slog.Info("web console listening", "addr", addr)
			return serve(l)
		}
		slog.Warn("cannot listen yet, will retry", "addr", addr, "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, listenRetryMax)
	}
}

// hostHasAddr reports whether addr (host:port) names an address this host has
// now. A wildcard, a name or something unparsable counts as present, leaving
// the runtime to judge it. A variable for tests.
var hostHasAddr = func(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
		return true
	}
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, a := range ifaces {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// splitPresent divides a list into the addresses the host has and those it
// does not have yet.
func splitPresent(list string) (present, missing []string) {
	for _, a := range splitAddrs(list) {
		if hostHasAddr(a) {
			present = append(present, a)
		} else {
			missing = append(missing, a)
		}
	}
	return present, missing
}
