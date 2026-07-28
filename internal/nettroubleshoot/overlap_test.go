package nettroubleshoot

import (
	"net"
	"testing"
)

func mustParseCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return n
}

func TestCIDRsOverlap(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", "10.4.0.0/24", "10.4.0.0/24", true},
		{"bridge subnet nested in LAN /16", "10.4.0.0/16", "10.4.0.0/24", true},
		{"LAN nested in bridge subnet", "10.4.0.0/24", "10.4.0.0/16", true},
		{"disjoint", "10.4.0.0/24", "10.8.0.0/24", false},
		{"adjacent but disjoint /24s", "10.4.0.0/24", "10.4.1.0/24", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := mustParseCIDR(t, c.a)
			b := mustParseCIDR(t, c.b)
			if got := CIDRsOverlap(a, b); got != c.want {
				t.Errorf("CIDRsOverlap(%s, %s) = %v, want %v", c.a, c.b, got, c.want)
			}
		})
	}
}
