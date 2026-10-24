package types

import (
	"testing"
	"time"
)

func TestSpecHash(t *testing.T) {
	base := Workload{ID: "w1", Kind: KindContainer,
		Container:       &ContainerSpec{Name: "web", Image: "nginx", SecretRefs: map[string]string{"TOKEN": "api-token"}},
		PortAllocations: []PortAllocation{{ContainerPort: 80, AllocatedPort: 30001, Protocol: "tcp"}}}
	h := SpecHash(base)

	same := base
	same.Phase, same.NodeID, same.PlacedAt = PhaseRunning, "n2", time.Now()
	if SpecHash(same) != h {
		t.Error("hash changed with phase, node or placement time")
	}

	ports := base
	ports.PortAllocations = []PortAllocation{{ContainerPort: 80, AllocatedPort: 30002, Protocol: "tcp"}}
	image := base
	image.Container = &ContainerSpec{Name: "web", Image: "nginx:1.27", SecretRefs: base.Container.SecretRefs}
	other := base
	other.ID = "w2"
	for name, wl := range map[string]Workload{"ports": ports, "image": image, "id": other} {
		if SpecHash(wl) == h {
			t.Errorf("hash unchanged after %s changed", name)
		}
	}

	stack := Workload{ID: "s1", Kind: KindStack, Stack: &ComposeStackSpec{Name: "shop", ComposeYAML: "services: {}"}}
	resolved := stack
	resolved.Stack = &ComposeStackSpec{Name: "shop", ComposeYAML: "services: {}", ResolvedEnv: []string{"TOKEN=s3cret"}}
	if SpecHash(stack) != SpecHash(resolved) {
		t.Error("resolved secret values changed the hash")
	}
}
