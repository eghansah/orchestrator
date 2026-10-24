package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// SpecHash fingerprints what placing w creates: its identity, its spec as
// stored in Raft and its host port allocations. Secret and config refs count
// by name only. It must be computed on the committed workload, before refs
// are resolved, so it never covers resolved values; a rotated secret
// therefore leaves the hash unchanged (picking that up is the rotation
// policy's job, not placement's). Phase, node and timestamps are excluded.
func SpecHash(w Workload) string {
	in := struct {
		ID        string
		Kind      WorkloadKind
		Container *ContainerSpec
		Stack     *ComposeStackSpec
		Ports     []PortAllocation
	}{ID: w.ID, Kind: w.Kind, Container: w.Container, Ports: w.PortAllocations}
	if w.Stack != nil {
		s := *w.Stack
		s.ResolvedEnv = nil
		in.Stack = &s
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "" // unreachable for these types; "" means "always replace"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}
