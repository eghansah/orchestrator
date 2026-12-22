package types

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// MinMemoryBytes is the smallest memory limit the container runtime accepts.
const MinMemoryBytes = 6 << 20

// Resources is an amount of CPU and memory. For a workload it is what one
// instance reserves on its node; zero means nothing is reserved.
type Resources struct {
	CPUMillis   uint64 // thousandths of a CPU
	MemoryBytes uint64
}

func (r Resources) IsZero() bool { return r == Resources{} }

func (r Resources) Add(o Resources) Resources {
	return Resources{CPUMillis: r.CPUMillis + o.CPUMillis, MemoryBytes: r.MemoryBytes + o.MemoryBytes}
}

func (r Resources) String() string {
	var parts []string
	if r.CPUMillis > 0 {
		parts = append(parts, FormatCPUs(r.CPUMillis)+" CPUs")
	}
	if r.MemoryBytes > 0 {
		parts = append(parts, FormatMemory(r.MemoryBytes)+" of memory")
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, " and ")
}

// ParseCPUs reads a CPU count such as "0.5" or "2" as thousandths of a CPU;
// "" is 0, meaning no limit.
func ParseCPUs(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	// Written so that NaN is refused too.
	if err != nil || !(v >= 0.01 && v <= 100000) {
		return 0, fmt.Errorf("invalid CPU limit %q: give a number of CPUs, at least 0.01, such as 0.5 or 2", s)
	}
	return uint32(math.Round(v * 1000)), nil
}

// ParseMemory reads a size such as "512m", "1.5GiB" or a byte count, with
// binary units as in Compose; "" is 0, meaning no limit.
func ParseMemory(s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	lower := strings.ToLower(strings.TrimSpace(s))
	unit := strings.TrimLeft(lower, "0123456789.")
	shift, ok := map[string]int{
		"": 0, "b": 0,
		"k": 10, "kb": 10, "kib": 10,
		"m": 20, "mb": 20, "mib": 20,
		"g": 30, "gb": 30, "gib": 30,
		"t": 40, "tb": 40, "tib": 40,
	}[strings.TrimSpace(unit)]
	v, err := strconv.ParseFloat(strings.TrimSuffix(lower, unit), 64)
	bytes := v * float64(uint64(1)<<shift)
	if err != nil || !ok || !(bytes >= MinMemoryBytes && bytes < 1<<62) {
		return 0, fmt.Errorf("invalid memory limit %q: give a size of at least 6m, such as 256m or 2g", s)
	}
	return uint64(bytes), nil
}

// FormatCPUs writes thousandths of a CPU as ParseCPUs reads them.
func FormatCPUs(millis uint64) string {
	return strconv.FormatFloat(float64(millis)/1000, 'f', -1, 64)
}

// FormatMemory writes a byte count in the largest unit that keeps it exact to
// one decimal, as ParseMemory reads them.
func FormatMemory(b uint64) string {
	for _, u := range []struct {
		shift int
		name  string
	}{{30, "GiB"}, {20, "MiB"}, {10, "KiB"}} {
		size := uint64(1) << u.shift
		if b >= size && (b >= 10*size || b%(size/8) == 0) {
			return strings.TrimSuffix(strconv.FormatFloat(float64(b)/float64(size), 'f', 1, 64), ".0") + u.name
		}
	}
	return strconv.FormatUint(b, 10) + "B"
}

// ValidateLimits checks limits that arrived already converted to numbers.
func ValidateLimits(cpuMillis uint32, memoryBytes uint64) error {
	if cpuMillis != 0 && cpuMillis < 10 {
		return errors.New("a CPU limit must be at least 0.01")
	}
	if memoryBytes != 0 && memoryBytes < MinMemoryBytes {
		return errors.New("a memory limit must be at least 6m")
	}
	return nil
}

// Reserves is what one instance of w reserves on its node. A container
// reserves its limits. A stack reserves the sum over its services of their
// deploy.resources reservations, or else their limits.
func (w Workload) Reserves() Resources {
	switch {
	case w.Container != nil:
		return Resources{CPUMillis: uint64(w.Container.CPUMillis), MemoryBytes: w.Container.MemoryBytes}
	case w.Stack != nil:
		r, _ := ComposeResources(w.Stack.ComposeYAML)
		return r
	}
	return Resources{}
}

// ComposeResources adds up what the services of a compose file reserve.
// Services behind a profile are left out, as `compose up` does not start them.
// A value holding a "$" is filled in on the node and cannot be counted here.
// An unreadable value is an error; the rest are still added up.
func ComposeResources(composeYAML string) (Resources, error) {
	type amounts struct {
		CPUs   any `yaml:"cpus"`
		Memory any `yaml:"memory"`
	}
	var doc struct {
		Services map[string]struct {
			Profiles []string `yaml:"profiles"`
			CPUs     any      `yaml:"cpus"`
			MemLimit any      `yaml:"mem_limit"`
			Scale    *int     `yaml:"scale"`
			Deploy   struct {
				Replicas  *int `yaml:"replicas"`
				Resources struct {
					Limits       amounts `yaml:"limits"`
					Reservations amounts `yaml:"reservations"`
				} `yaml:"resources"`
			} `yaml:"deploy"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return Resources{}, fmt.Errorf("read compose file: %w", err)
	}

	var total Resources
	var first error
	// value returns the first of the settings that is present.
	value := func(service string, parse func(string) (uint64, error), settings ...any) uint64 {
		for _, v := range settings {
			if v == nil {
				continue
			}
			s := fmt.Sprint(v)
			if strings.Contains(s, "$") || s == "0" {
				return 0
			}
			n, err := parse(s)
			if err != nil && first == nil {
				first = fmt.Errorf("service %q: %w", service, err)
			}
			return n
		}
		return 0
	}
	cpus := func(s string) (uint64, error) {
		n, err := ParseCPUs(s)
		return uint64(n), err
	}
	for name, svc := range doc.Services {
		if len(svc.Profiles) > 0 {
			continue
		}
		count := 1
		if svc.Scale != nil {
			count = max(0, *svc.Scale)
		}
		if svc.Deploy.Replicas != nil {
			count = max(0, *svc.Deploy.Replicas)
		}
		res := svc.Deploy.Resources
		total.CPUMillis += uint64(count) * value(name, cpus, res.Reservations.CPUs, res.Limits.CPUs, svc.CPUs)
		total.MemoryBytes += uint64(count) * value(name, ParseMemory, res.Reservations.Memory, res.Limits.Memory, svc.MemLimit)
	}
	return total, first
}
