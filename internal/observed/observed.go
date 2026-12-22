// Package observed holds what nodes last reported about their containers.
// It is what was seen, not what is wanted: it is not replicated through Raft,
// and it is empty after a restart until the nodes report again.
package observed

import (
	"maps"
	"sync"

	"github.com/eghansah/orchestrator/pkg/types"
)

// Store keeps the latest report from each node.
type Store struct {
	mu     sync.RWMutex
	states map[string]types.ActualWorkloadState // node ID → last report
}

func NewStore() *Store {
	return &Store{states: make(map[string]types.ActualWorkloadState)}
}

// Record replaces what is known about the reporting node.
func (s *Store) Record(state types.ActualWorkloadState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[state.NodeID] = state
}

// AllStates returns a copy of the latest report of every node that has sent one.
func (s *Store) AllStates() map[string]types.ActualWorkloadState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.states)
}
