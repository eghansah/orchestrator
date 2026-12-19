package meshcidr

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, ok := range []string{"172.29.0.0/16", "172.29.0.0/24", "198.19.0.0/16", Legacy, "172.16.0.0/12", " 172.29.0.0/16 "} {
		if _, err := Parse(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for cidr, want := range map[string]string{
		"nonsense":          "use a form like",
		"172.29.0.0/25":     "too small",
		"172.29.0.0/32":     "too small",
		"0.0.0.0/0":         "too large",
		"172.0.0.0/8":       "too large",
		"172.29.1.5/16":     "did you mean 172.29.0.0/16",
		"fd00::/48":         "IPv4",
		"127.0.0.0/16":      "loopback",
		"169.254.0.0/16":    "link-local",
		"224.0.0.0/12":      "multicast",
		"240.0.0.0/12":      "reserved",
		"0.0.0.0/12":        "this-network",
		"::ffff:1.2.3.0/24": "",
	} {
		_, err := Parse(cidr)
		if want == "" {
			continue // IPv4-mapped forms are accepted or refused; only the others are pinned
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want one containing %q", cidr, err, want)
		}
	}
	if p, _ := Parse(" 172.29.0.0/16 "); p.String() != "172.29.0.0/16" {
		t.Errorf("not canonical: %s", p)
	}
}

func TestConflictsFindsWhatOverlaps(t *testing.T) {
	nets := []HostNet{
		{What: `interface "tailscale0"`, Prefix: netip.MustParsePrefix("100.94.68.104/32")},
		{What: `interface "eth0"`, Prefix: netip.MustParsePrefix("192.168.68.0/22")},
		{What: "route via tun0", Prefix: netip.MustParsePrefix("172.16.0.0/24")},
		{What: `interface "docker0"`, Prefix: netip.MustParsePrefix("172.17.0.0/16")},
	}
	for cidr, want := range map[string][]string{
		"172.29.0.0/16": nil,                 // clear
		Legacy:          {"tailscale0"},      // the clash that started this
		"172.16.0.0/12": {"tun0", "docker0"}, // the whole /12 swallows both
		"172.17.0.0/16": {"docker0"},         // exact match
		"172.17.5.0/24": {"docker0"},         // inside a host network
	} {
		got := Conflicts(netip.MustParsePrefix(cidr), nets)
		var names []string
		for _, c := range got {
			names = append(names, c.What)
		}
		joined := strings.Join(names, " ")
		if len(got) != len(want) {
			t.Errorf("%s: conflicts %v, want %v", cidr, names, want)
			continue
		}
		for _, w := range want {
			if !strings.Contains(joined, w) {
				t.Errorf("%s: %v lacks %s", cidr, names, w)
			}
		}
	}
	msg := Describe(netip.MustParsePrefix(Legacy), Conflicts(netip.MustParsePrefix(Legacy), nets))
	for _, w := range []string{"100.64.0.0/10", `interface "tailscale0" is on 100.94.68.104/32`, "172.29.0.0/16"} {
		if !strings.Contains(msg, w) {
			t.Errorf("message lacks %q:\n%s", w, msg)
		}
	}
	if Describe(netip.MustParsePrefix("172.29.0.0/16"), nil) != "" {
		t.Error("no conflicts must give no message")
	}
}

func TestReadRoutesParsesTheKernelTable(t *testing.T) {
	// Destination and Mask are little-endian hex: 0A06600 → 10.6.96.0, 00F0FFFF → 255.255.240.0.
	table := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"wlp1\t00000000\t0144A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n" + // default route: skipped
		"tun0\t0060060A\t010010AC\t0003\t0\t0\t50\t00F0FFFF\t0\t0\t0\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
		"down0\t0000FEA9\t00000000\t0000\t0\t0\t0\t0000FFFF\t0\t0\t0\n" + // not RTF_UP: skipped
		"lo\t0000007F\t00000000\t0001\t0\t0\t0\t000000FF\t0\t0\t0\n" // loopback: skipped
	path := filepath.Join(t.TempDir(), "route")
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readRoutes(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"route via tun0": "10.6.96.0/20", "route via docker0": "172.17.0.0/16"}
	if len(got) != len(want) {
		t.Fatalf("routes = %v", got)
	}
	for _, r := range got {
		if want[r.What] != r.Prefix.String() {
			t.Errorf("%s parsed as %s, want %s", r.What, r.Prefix, want[r.What])
		}
	}
}

func TestHostConflictsRunsOnThisHost(t *testing.T) {
	// Not a pin on the result, only that reading the real host works.
	if _, err := HostNets(); err != nil {
		t.Fatal(err)
	}
	_ = HostConflicts(netip.MustParsePrefix(Default))
}
