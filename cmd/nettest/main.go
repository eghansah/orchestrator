// nettest is a throwaway connectivity-test probe run as an ephemeral
// (--rm) container by the network troubleshooter (internal/nettroubleshoot).
// It TCP-dials a target and reports its own network view (addresses, routes)
// so the caller can see exactly what routing decision a container on a given
// nerdctl network would make. Deliberately does not use ICMP (raw sockets
// are outside this project's usermode constraints) and reads its own routes
// via read-only netlink calls, which need no special capabilities.
//
//go:build linux

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/vishvananda/netlink"
)

type addrInfo struct {
	Iface string `json:"iface"`
	Addr  string `json:"addr"`
}

type routeInfo struct {
	Dst string `json:"dst"` // "default" or a CIDR
	Via string `json:"via,omitempty"`
	Dev string `json:"dev"`
}

type result struct {
	Target    string      `json:"target"`
	Success   bool        `json:"success"`
	LatencyMs int64       `json:"latency_ms,omitempty"`
	Error     string      `json:"error,omitempty"`
	Addrs     []addrInfo  `json:"addrs"`
	Routes    []routeInfo `json:"routes"`
}

func main() {
	target := flag.String("target", "", "host:port to TCP-dial")
	timeout := flag.Duration("timeout", 3*time.Second, "dial timeout")
	flag.Parse()

	if *target == "" {
		fmt.Fprintln(os.Stderr, "usage: nettest --target host:port [--timeout 3s]")
		os.Exit(2)
	}

	res := result{Target: *target}
	res.Addrs = collectAddrs()
	res.Routes = collectRoutes()

	start := time.Now()
	conn, err := net.DialTimeout("tcp", *target, *timeout)
	res.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Success = false
		res.Error = err.Error()
	} else {
		res.Success = true
		_ = conn.Close()
	}

	_ = json.NewEncoder(os.Stdout).Encode(res)
}

// collectAddrs lists this netns's own IPv4 addresses. Read-only, needs no
// capabilities.
func collectAddrs() []addrInfo {
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil
	}
	out := make([]addrInfo, 0, len(addrs))
	for _, a := range addrs {
		iface := ""
		if link, err := netlink.LinkByIndex(a.LinkIndex); err == nil {
			iface = link.Attrs().Name
		}
		out = append(out, addrInfo{Iface: iface, Addr: a.IPNet.String()})
	}
	return out
}

// collectRoutes lists this netns's own IPv4 routing table. Read-only, needs
// no capabilities.
func collectRoutes() []routeInfo {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil
	}
	out := make([]routeInfo, 0, len(routes))
	for _, r := range routes {
		ri := routeInfo{Dst: "default"}
		if r.Dst != nil {
			ri.Dst = r.Dst.String()
		}
		if r.Gw != nil {
			ri.Via = r.Gw.String()
		}
		if link, err := netlink.LinkByIndex(r.LinkIndex); err == nil {
			ri.Dev = link.Attrs().Name
		}
		out = append(out, ri)
	}
	return out
}
