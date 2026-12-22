package types

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseLimits(t *testing.T) {
	for in, want := range map[string]uint32{"": 0, "0.5": 500, "2": 2000, "1.2345": 1235} {
		if got, err := ParseCPUs(in); err != nil || got != want {
			t.Errorf("ParseCPUs(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"0", "-1", "half", "NaN", "Inf", "0.001"} {
		if _, err := ParseCPUs(in); err == nil {
			t.Errorf("ParseCPUs(%q) was accepted", in)
		}
	}
	for in, want := range map[string]uint64{
		"": 0, "512m": 512 << 20, "1.5GiB": 3 << 29, "64MB": 64 << 20, "8388608": 8 << 20,
	} {
		if got, err := ParseMemory(in); err != nil || got != want {
			t.Errorf("ParseMemory(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"1m", "-1g", "1x", "g", "0"} {
		if _, err := ParseMemory(in); err == nil {
			t.Errorf("ParseMemory(%q) was accepted", in)
		}
	}
	for _, b := range []uint64{6 << 20, 3 << 29, 512 << 20, 16_700_000_000} {
		if _, err := ParseMemory(FormatMemory(b)); err != nil {
			t.Errorf("FormatMemory(%d) = %q is not readable: %v", b, FormatMemory(b), err)
		}
	}
}

func TestComposeResources(t *testing.T) {
	got, err := ComposeResources(`
services:
  api:
    image: a
    deploy:
      replicas: 2
      resources:
        limits: {cpus: "1", memory: 512M}
        reservations: {memory: 128M}
  db:
    image: b
    cpus: 0.5
    mem_limit: 256m
  templated:
    image: c
    mem_limit: ${MEM}
  debug:
    image: d
    profiles: [debug]
    mem_limit: 8g
`)
	want := Resources{CPUMillis: 2500, MemoryBytes: (2*128 + 256) << 20}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	if _, err := ComposeResources("services: {a: {image: a, mem_limit: lots}}"); err == nil {
		t.Fatal("an unreadable limit was accepted")
	}
}

// Workloads that set no limits must keep the hash their containers carry.
func TestLimitsDoNotChangeExistingSpecHash(t *testing.T) {
	w := Workload{ID: "a", Container: &ContainerSpec{Name: "a", Image: "i"}}
	b, err := json.Marshal(w.Container)
	if err != nil || strings.Contains(string(b), "CPUMillis") || strings.Contains(string(b), "MemoryBytes") {
		t.Fatalf("unset limits are encoded: %s, %v", b, err)
	}
	before := SpecHash(w)
	w.Container.MemoryBytes = 64 << 20
	if SpecHash(w) == before {
		t.Fatal("a new limit must recreate the container")
	}
}
