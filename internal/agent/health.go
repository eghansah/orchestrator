package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/eghansah/orchestrator/internal/wlmtls"
	"github.com/eghansah/orchestrator/pkg/types"
)

const (
	// healthThreshold is how many probes in a row must agree before a
	// container is reported healthy or unhealthy, so that one slow answer
	// does not flip it.
	healthThreshold = 3
	healthTimeout   = 3 * time.Second
)

var healthClient = &http.Client{
	Timeout: healthTimeout,
	// Never through a proxy, and a redirect counts as an answer.
	Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type healthRecord struct {
	passes, failures int
	health, detail   string
}

// checkHealth probes the running containers that declare a health path, on the
// loopback port the orchestrator published them on, and fills in their Health.
func (a *Agent) checkHealth(ctx context.Context, containers []types.ActualContainer) {
	var wg sync.WaitGroup
	results := make([]error, len(containers))
	probed := make([]bool, len(containers))
	for i, c := range containers {
		if c.HealthPath == "" || c.State != types.StateRunning {
			continue
		}
		port := a.publishedPort(c.WorkloadID)
		if port == 0 {
			continue
		}
		probed[i] = true
		client, scheme := healthClient, "http"
		if c.MTLS != nil && a.mtls != nil {
			// The proxy admits the node's health identity and no plaintext.
			client, scheme = tlsHealthClient(a.mtls.HealthTLS(a.identityOf(c.WorkloadID))), "https"
		}
		wg.Go(func() { results[i] = probe(ctx, client, scheme, port, c.HealthPath) })
	}
	wg.Wait()

	a.mu.Lock()
	defer a.mu.Unlock()
	seen := make(map[string]*healthRecord, len(containers))
	for i := range containers {
		if !probed[i] {
			continue
		}
		c := &containers[i]
		r := a.health[c.ContainerID]
		if r == nil {
			r = &healthRecord{}
		}
		r.record(results[i])
		seen[c.ContainerID] = r
		c.Health, c.HealthDetail = r.health, r.detail
	}
	a.health = seen // forget containers that are gone or stopped
}

func (r *healthRecord) record(err error) {
	if err == nil {
		r.passes, r.failures = r.passes+1, 0
		if r.passes >= healthThreshold {
			r.health, r.detail = types.Healthy, ""
		}
		return
	}
	r.passes, r.failures = 0, r.failures+1
	r.detail = err.Error()
	if r.failures >= healthThreshold {
		r.health = types.Unhealthy
	}
}

func (a *Agent) publishedPort(workloadID string) uint32 {
	var ports []types.PortAllocation
	if a.cluster != nil {
		wl, _ := a.cluster.Workload(workloadID)
		ports = wl.PortAllocations
	}
	if len(ports) == 0 {
		a.mu.RLock()
		ports = a.workloads[workloadID].PortAllocations
		a.mu.RUnlock()
	}
	if len(ports) == 0 {
		return 0
	}
	return ports[0].AllocatedPort
}

func tlsHealthClient(cfg *tls.Config) *http.Client {
	c := *healthClient
	c.Transport = &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: cfg}
	return &c
}

func (a *Agent) identityOf(workloadID string) string {
	if a.cluster != nil {
		if wl, ok := a.cluster.Workload(workloadID); ok {
			return wlmtls.Identity(wl)
		}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return wlmtls.Identity(a.workloads[workloadID])
}

func probe(ctx context.Context, client *http.Client, scheme string, port uint32, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s://127.0.0.1:%d%s", scheme, port, path), nil)
	if err != nil {
		return fmt.Errorf("health check %s: %w", path, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("health check GET %s: no answer", path)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("health check GET %s returned %d", path, resp.StatusCode)
	}
	return nil
}
