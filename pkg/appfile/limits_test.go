package appfile

import "testing"

func TestLimits(t *testing.T) {
	for _, service := range []string{
		"{image: a, deploy: {resources: {limits: {cpus: '0.5', memory: 256M}}}}",
		"{image: a, cpus: 0.5, mem_limit: 256m}",
	} {
		m, _, err := Parse([]byte("name: web\nservices:\n  web: " + service + "\n"))
		if err != nil || m.CPUMillis != 500 || m.MemoryBytes != 256<<20 {
			t.Fatalf("%s: %+v, %v", service, m, err)
		}
		written, err := Marshal(m, false)
		if err != nil {
			t.Fatal(err)
		}
		again, _, err := Parse(written)
		if err != nil || again.CPUMillis != m.CPUMillis || again.MemoryBytes != m.MemoryBytes {
			t.Fatalf("written as %s: %+v, %v", written, again, err)
		}
	}
	for _, service := range []string{
		"{image: a, mem_limit: lots}",
		"{image: a, mem_limit: 1g, deploy: {resources: {limits: {memory: 2g}}}}",
		"{image: a, deploy: {resources: {reservations: {memory: 1g}}}}",
		"{image: a, deploy: {resources: {limits: {pids: 5}}}}",
	} {
		if _, _, err := Parse([]byte("name: web\nservices:\n  web: " + service + "\n")); err == nil {
			t.Errorf("%s was accepted", service)
		}
	}
}
