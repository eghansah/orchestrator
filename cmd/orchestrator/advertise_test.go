package main

import "testing"

func TestAdvertiseAddr(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:7946":   "100.64.0.1:7946",
		"[::]:7946":      "100.64.0.1:7946",
		":7946":          "100.64.0.1:7946",
		"10.0.0.5:7946":  "10.0.0.5:7946",
		"127.0.0.1:7946": "127.0.0.1:7946",
		"node1:7946":     "node1:7946",
	} {
		if got := advertiseAddr(listen, "100.64.0.1"); got != want {
			t.Errorf("%s: %s, want %s", listen, got, want)
		}
	}
}
