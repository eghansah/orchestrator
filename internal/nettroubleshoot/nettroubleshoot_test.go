package nettroubleshoot

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/proxycfg"
)

func TestDefaultNetworkCombos(t *testing.T) {
	cases := []struct {
		name string
		nets []string
		want [][]string
	}{
		{
			name: "bridge and mesh0 both present: individual + combined",
			nets: []string{"bridge", "mesh0"},
			want: [][]string{{"bridge"}, {"mesh0"}, {"bridge", "mesh0"}},
		},
		{
			name: "bridge only: no combined combo",
			nets: []string{"bridge"},
			want: [][]string{{"bridge"}},
		},
		{
			name: "extra network alongside bridge+mesh0: still just one combined combo",
			nets: []string{"bridge", "mesh0", "custom0"},
			want: [][]string{{"bridge"}, {"mesh0"}, {"custom0"}, {"bridge", "mesh0"}},
		},
		{
			name: "no networks",
			nets: nil,
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			report := &Report{}
			for _, n := range c.nets {
				report.Networks = append(report.Networks, NetworkInfo{Name: n})
			}
			got := DefaultNetworkCombos(report)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("DefaultNetworkCombos() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReportShowsProxyListeners(t *testing.T) {
	now := time.Now()
	r := &Report{GeneratedAt: now, Proxy: &ProxyListeners{ListenerStatus: proxycfg.ListenerStatus{
		UpdatedAt: now, PID: 42, Listeners: []proxycfg.ListenerState{
			{Addr: "10.0.0.1:40001", Service: "web", Ready: true, Backends: []string{"127.0.0.1:30000"}, Since: now},
			{Addr: "10.0.0.1:40002", Service: "db", Attempts: 4, Since: now.Add(-30 * time.Second),
				Error: "listen tcp 10.0.0.1:40002: bind: address already in use"},
		}}}}
	out := r.String()
	for _, want := range []string{"SERVICE LISTENERS", "[OK]   10.0.0.1:40001", "[FAIL] 10.0.0.1:40002",
		"address already in use", "4 failed binds", "ss -ltnp"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "probably not running") {
		t.Error("fresh status reported as stale")
	}

	r.Proxy.Stale = true
	if out := r.String(); !strings.Contains(out, "probably not running") {
		t.Errorf("stale status not flagged:\n%s", out)
	}
	r.Proxy = nil
	if strings.Contains(r.String(), "SERVICE LISTENERS") {
		t.Error("section shown with no proxyd status")
	}
}

func TestReadProxyListenersMarksOldStatusStale(t *testing.T) {
	dir := t.TempDir()
	if got := ReadProxyListeners(dir, time.Now()); got != nil {
		t.Fatalf("no file should give nil, got %+v", got)
	}
	if err := os.MkdirAll(filepath.Join(dir, "proxy"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-5 * time.Minute)
	if err := proxycfg.WriteListenerStatus(proxycfg.StatusPathFor(dir), proxycfg.ListenerStatus{UpdatedAt: old, PID: 1}); err != nil {
		t.Fatal(err)
	}
	if got := ReadProxyListeners(dir, time.Now()); got == nil || !got.Stale {
		t.Fatalf("old status should be stale: %+v", got)
	}
}

func TestAnalyzeResolvers(t *testing.T) {
	good := nerdctl.ContainerResolver{Container: "api", ResolvConf: nerdctl.ResolvConf{Nameservers: []string{"100.64.1.1", "10.0.2.1"}, Search: []string{"svc.local", "mesh"}}}
	bad := nerdctl.ContainerResolver{Container: "db", ResolvConf: nerdctl.ResolvConf{Nameservers: []string{"10.0.2.1", "100.64.1.1"}}}
	none := nerdctl.ContainerResolver{Container: "x"}

	r := AnalyzeResolvers("100.64.1.1", 53, []nerdctl.ContainerResolver{good, bad, none})
	if r.Problem != "" {
		t.Fatalf("node problem: %s", r.Problem)
	}
	if !r.Containers[0].OK || r.Containers[1].OK || r.Containers[2].OK {
		t.Fatalf("verdicts wrong: %+v", r.Containers)
	}
	if p := r.Containers[1].Problem; !strings.Contains(p, "10.0.2.1") || !strings.Contains(p, "no such host") {
		t.Errorf("problem not actionable: %q", p)
	}

	if r := AnalyzeResolvers("", 0, []nerdctl.ContainerResolver{good}); !strings.Contains(r.Problem, "--dns-addr") || r.Containers[0].OK {
		t.Errorf("DNS off: %+v", r)
	}
	if r := AnalyzeResolvers("10.0.0.5", 5353, []nerdctl.ContainerResolver{good}); !strings.Contains(r.Problem, "5353") || !strings.Contains(r.Problem, "mesh gateway") || r.Containers[0].OK {
		t.Errorf("non-53 port: %+v", r)
	}
}

func TestReportShowsContainerResolvers(t *testing.T) {
	r := &Report{GeneratedAt: time.Now(), Resolvers: AnalyzeResolvers("100.64.1.1", 53, []nerdctl.ContainerResolver{
		{Container: "api", ResolvConf: nerdctl.ResolvConf{Nameservers: []string{"100.64.1.1"}}},
		{Container: "db", ResolvConf: nerdctl.ResolvConf{Nameservers: []string{"10.0.2.1", "100.64.1.1"}}},
	})}
	out := r.String()
	for _, want := range []string{"CONTAINER RESOLVERS", "svc.local resolver: 100.64.1.1 port 53", "[OK] api", "[FAIL] db", "first nameserver is 10.0.2.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}
