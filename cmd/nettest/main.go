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
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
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
	Target      string      `json:"target"`
	Resolver    string      `json:"resolver,omitempty"`     // first nameserver in this container's resolv.conf
	ResolvedIPs []string    `json:"resolved_ips,omitempty"` // empty when target is an IP literal
	DNSError    string      `json:"dns_error,omitempty"`    // set when resolution failed; no dial attempted
	Dialed      string      `json:"dialed,omitempty"`       // the IP:port actually dialed
	Success     bool        `json:"success"`
	LatencyMs   int64       `json:"latency_ms,omitempty"`
	Error       string      `json:"error,omitempty"`
	Addrs       []addrInfo  `json:"addrs"`
	Routes      []routeInfo `json:"routes"`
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

	// Resolve and dial as separate stages, so a lookup failure is never
	// reported as a connection (route, tunnel or listener) failure.
	host, port, err := net.SplitHostPort(*target)
	if err != nil {
		res.Error = err.Error()
		_ = json.NewEncoder(os.Stdout).Encode(res)
		return
	}
	res.Resolver = firstNameserver()
	addr := *target
	if net.ParseIP(host) == nil {
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		cancel()
		if err != nil {
			res.DNSError = err.Error()
			_ = json.NewEncoder(os.Stdout).Encode(res)
			return
		}
		for _, ip := range ips {
			res.ResolvedIPs = append(res.ResolvedIPs, ip.IP.String())
		}
		addr = net.JoinHostPort(res.ResolvedIPs[0], port)
	}
	res.Dialed = addr

	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, *timeout)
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

// firstNameserver returns the first nameserver in /etc/resolv.conf.
func firstNameserver() string {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "nameserver" {
			return fields[1]
		}
	}
	return ""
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
