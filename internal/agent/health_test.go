package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestCheckHealth(t *testing.T) {
	var code atomic.Int32
	code.Store(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/up" {
			t.Errorf("probed %s", r.URL.Path)
		}
		w.Header().Set("Location", "http://192.0.2.1/elsewhere")
		w.WriteHeader(int(code.Load()))
	}))
	defer srv.Close()
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(p)

	a := &Agent{workloads: map[string]types.Workload{"w": {PortAllocations: []types.PortAllocation{{AllocatedPort: uint32(port)}}}}}
	poll := func() types.ActualContainer {
		c := []types.ActualContainer{{ContainerID: "c1", WorkloadID: "w", State: types.StateRunning, HealthPath: "/up"}}
		a.checkHealth(context.Background(), c)
		return c[0]
	}
	expect := func(step string, want ...string) {
		t.Helper()
		for i, w := range want {
			if got := poll().Health; got != w {
				t.Errorf("%s, probe %d: %q, want %q", step, i+1, got, w)
			}
		}
	}
	expect("starting", "", "", types.Healthy)
	code.Store(500)
	expect("failing", types.Healthy, types.Healthy, types.Unhealthy)
	if d := poll().HealthDetail; d != "health check GET /up returned 500" {
		t.Errorf("detail %q", d)
	}
	code.Store(302) // answered; not followed
	expect("redirecting", types.Unhealthy, types.Unhealthy, types.Healthy)
}
