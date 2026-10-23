package nettroubleshoot

import "testing"

func TestParseNettestOutput_Success(t *testing.T) {
	raw := `{"target":"10.0.0.5:80","success":true,"latency_ms":12,"addrs":[{"iface":"eth0","addr":"10.4.0.7/24"}],"routes":[{"dst":"default","via":"10.4.0.1","dev":"eth0"},{"dst":"10.4.0.0/24","dev":"eth0"}]}`
	cr := parseNettestOutput([]string{"bridge"}, "10.0.0.5:80", []byte(raw))

	if !cr.Success {
		t.Error("expected Success=true")
	}
	if cr.LatencyMs != 12 {
		t.Errorf("LatencyMs = %d, want 12", cr.LatencyMs)
	}
	if cr.Error != "" {
		t.Errorf("Error = %q, want empty", cr.Error)
	}
	wantAddrs := []string{"eth0 10.4.0.7/24"}
	if len(cr.Addrs) != 1 || cr.Addrs[0] != wantAddrs[0] {
		t.Errorf("Addrs = %v, want %v", cr.Addrs, wantAddrs)
	}
	wantRoutes := []string{"default via 10.4.0.1 dev eth0", "10.4.0.0/24 dev eth0"}
	if len(cr.Routes) != 2 || cr.Routes[0] != wantRoutes[0] || cr.Routes[1] != wantRoutes[1] {
		t.Errorf("Routes = %v, want %v", cr.Routes, wantRoutes)
	}
}

func TestParseNettestOutput_Failure(t *testing.T) {
	raw := `{"target":"10.0.0.5:80","success":false,"latency_ms":3001,"error":"dial tcp 10.0.0.5:80: i/o timeout","addrs":[],"routes":[]}`
	cr := parseNettestOutput([]string{"mesh0"}, "10.0.0.5:80", []byte(raw))

	if cr.Success {
		t.Error("expected Success=false")
	}
	if cr.Error == "" {
		t.Error("expected a non-empty Error")
	}
}

func TestParseNettestOutput_InvalidJSON(t *testing.T) {
	cr := parseNettestOutput([]string{"bridge"}, "10.0.0.5:80", []byte("not json"))
	if cr.Success {
		t.Error("expected Success=false for invalid JSON")
	}
	if cr.Error == "" {
		t.Error("expected a parse error message")
	}
}

func TestFailureStagesAreDistinct(t *testing.T) {
	for raw, want := range map[string]string{
		`{"target":"web.mesh:80","resolver":"100.64.1.1","dns_error":"lookup web.mesh: no such host","success":false}`:                                                  "discovery",
		`{"target":"web.mesh:80","resolved_ips":["100.64.2.5"],"dialed":"100.64.2.5:80","success":false,"error":"dial tcp 100.64.2.5:80: connect: connection refused"}`: "destination-listener",
		`{"target":"100.64.2.5:80","success":false,"error":"dial tcp 100.64.2.5:80: i/o timeout"}`:                                                                      "tunnel-or-forwarding",
		`{"target":"100.64.2.5:80","success":false,"error":"dial tcp 100.64.2.5:80: connect: no route to host"}`:                                                        "route-gateway",
		`{"target":"100.64.2.5:80","success":true}`: "",
	} {
		cr := parseNettestOutput([]string{"bridge", "mesh0"}, "", []byte(raw))
		if got := cr.FailureStage(); got != want {
			t.Errorf("%s: stage %q, want %q", raw, got, want)
		}
	}
	if got := (ConnResult{Error: "context deadline exceeded", ProbeFailed: true}).FailureStage(); got != "probe" {
		t.Errorf("probe failure stage = %q", got)
	}
	cr := parseNettestOutput(nil, "", []byte(`{"resolver":"100.64.1.1","dns_error":"no such host"}`))
	if cr.Resolver != "100.64.1.1" || cr.Error == "" {
		t.Errorf("DNS failure not reported: %+v", cr)
	}
}
