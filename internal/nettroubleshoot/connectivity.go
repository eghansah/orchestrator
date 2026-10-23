package nettroubleshoot

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/eghansah/orchestrator/internal/nerdctl"
)

// nettestAddr/nettestRoute/nettestResult mirror the JSON shape cmd/nettest
// prints to stdout. Duplicated rather than imported — cmd/nettest is a main
// package and not importable, and the shape is small enough that a copy is
// cheaper than a shared package for it.
type nettestAddr struct {
	Iface string `json:"iface"`
	Addr  string `json:"addr"`
}

type nettestRoute struct {
	Dst string `json:"dst"`
	Via string `json:"via,omitempty"`
	Dev string `json:"dev"`
}

type nettestResult struct {
	Target      string         `json:"target"`
	Resolver    string         `json:"resolver"`
	ResolvedIPs []string       `json:"resolved_ips"`
	DNSError    string         `json:"dns_error"`
	Dialed      string         `json:"dialed"`
	Success     bool           `json:"success"`
	LatencyMs   int64          `json:"latency_ms,omitempty"`
	Error       string         `json:"error,omitempty"`
	Addrs       []nettestAddr  `json:"addrs"`
	Routes      []nettestRoute `json:"routes"`
}

// probeStartupMargin is added on top of the caller's dial timeout when
// bounding the ephemeral probe container's own lifetime, to leave room for
// image pull-from-cache, container start, and exit — none of which count
// against the TCP dial timeout nettest itself enforces.
const probeStartupMargin = 5 * time.Second

// TestConnectivity runs the nettest probe image once per entry in
// networkCombos (each entry is one or more network names attached together,
// see DefaultNetworkCombos), TCP-dialing target from inside each, and
// returns one ConnResult per combo in the same order. The probe image is
// pulled from image (expected to be the node's own loopback registry) before
// each combo — nerdctl caches it locally after the first pull, so repeat
// runs don't re-fetch it.
func TestConnectivity(ctx context.Context, nc *nerdctl.Client, image, target string, networkCombos [][]string, dialTimeout time.Duration) ([]ConnResult, error) {
	if err := nc.Pull(ctx, image, true); err != nil {
		return nil, fmt.Errorf("pull nettest probe image %q: %w", image, err)
	}

	results := make([]ConnResult, 0, len(networkCombos))
	for _, combo := range networkCombos {
		r := runOneTest(ctx, nc, image, target, combo, dialTimeout)
		r.Stage = r.FailureStage()
		results = append(results, r)
	}
	return results, nil
}

func runOneTest(ctx context.Context, nc *nerdctl.Client, image, target string, networks []string, dialTimeout time.Duration) ConnResult {
	args := []string{"--target", target, "--timeout", dialTimeout.String()}
	out, err := nc.RunEphemeral(ctx, image, networks, args, dialTimeout+probeStartupMargin)
	if err != nil {
		return ConnResult{Networks: networks, Target: target, Error: err.Error(), ProbeFailed: true}
	}
	return parseNettestOutput(networks, target, []byte(out))
}

// parseNettestOutput turns one line of cmd/nettest's JSON output into a
// ConnResult. Separated from the exec call so it can be unit-tested against
// a fixture without a live nerdctl daemon.
func parseNettestOutput(networks []string, target string, raw []byte) ConnResult {
	cr := ConnResult{Networks: networks, Target: target}

	var parsed nettestResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		cr.Error = fmt.Sprintf("parse probe output: %v", err)
		return cr
	}

	cr.Success = parsed.Success
	cr.LatencyMs = parsed.LatencyMs
	cr.Error = parsed.Error
	cr.Resolver = parsed.Resolver
	cr.ResolvedIPs = parsed.ResolvedIPs
	cr.DNSError = parsed.DNSError
	cr.Dialed = parsed.Dialed
	if cr.DNSError != "" && cr.Error == "" {
		cr.Error = "DNS lookup failed: " + cr.DNSError
	}
	for _, a := range parsed.Addrs {
		cr.Addrs = append(cr.Addrs, fmt.Sprintf("%s %s", a.Iface, a.Addr))
	}
	for _, r := range parsed.Routes {
		if r.Via != "" {
			cr.Routes = append(cr.Routes, fmt.Sprintf("%s via %s dev %s", r.Dst, r.Via, r.Dev))
		} else {
			cr.Routes = append(cr.Routes, fmt.Sprintf("%s dev %s", r.Dst, r.Dev))
		}
	}
	return cr
}
