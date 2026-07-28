//go:build linux

package main

import "testing"

func TestGatewayAddr(t *testing.T) {
	addr, err := gatewayAddr("100.64.3.1", "100.64.3.0/24")
	if err != nil {
		t.Fatalf("gatewayAddr: %v", err)
	}
	if got, want := addr.IPNet.String(), "100.64.3.1/24"; got != want {
		t.Errorf("addr = %q, want %q", got, want)
	}

	if _, err := gatewayAddr("100.64.3.1", "not-a-cidr"); err == nil {
		t.Error("expected error for invalid subnet")
	}

	if _, err := gatewayAddr("not-an-ip", "100.64.3.0/24"); err == nil {
		t.Error("expected error for invalid address")
	}
}

func TestGatewayAddr_DifferentPrefixLengths(t *testing.T) {
	cases := []struct {
		addr, subnet, want string
	}{
		{"100.64.0.1", "100.64.0.0/24", "100.64.0.1/24"},
		{"10.0.0.1", "10.0.0.0/16", "10.0.0.1/16"},
		{"192.168.5.1", "192.168.5.0/28", "192.168.5.1/28"},
	}
	for _, c := range cases {
		addr, err := gatewayAddr(c.addr, c.subnet)
		if err != nil {
			t.Errorf("gatewayAddr(%q, %q): %v", c.addr, c.subnet, err)
			continue
		}
		if got := addr.IPNet.String(); got != c.want {
			t.Errorf("gatewayAddr(%q, %q) = %q, want %q", c.addr, c.subnet, got, c.want)
		}
	}
}
