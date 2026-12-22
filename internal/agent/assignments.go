package agent

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/eghansah/orchestrator/pkg/types"
)

// assignment is what the agent keeps on disk about one workload, so that after
// a restart it can name what it was asked to run and still refuse a stale
// request. It holds no spec, environment or secret. A removed workload keeps
// its revision, so a late placement cannot bring it back.
type assignment struct {
	Revision uint64                 `json:"revision,omitempty"`
	Kind     types.WorkloadKind     `json:"kind,omitempty"`
	Name     string                 `json:"name,omitempty"` // empty once removed
	Ports    []types.PortAllocation `json:"ports,omitempty"`
}

// loadAssignments restores what an earlier agent process saved. A missing or
// unreadable file leaves the agent with what it can learn from the runtime.
func (a *Agent) loadAssignments() {
	data, err := os.ReadFile(a.assignmentsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var saved map[string]assignment
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		slog.Warn("agent: cannot read saved assignments", "path", a.assignmentsPath, "err", err)
		return
	}
	for id, s := range saved {
		if s.Revision > 0 {
			a.revisions[id] = s.Revision
		}
		if s.Name == "" {
			continue
		}
		wl := types.Workload{ID: id, Kind: s.Kind, PortAllocations: s.Ports}
		if s.Kind == types.KindStack {
			wl.Stack = &types.ComposeStackSpec{Name: s.Name}
		} else {
			wl.Container = &types.ContainerSpec{Name: s.Name}
		}
		a.workloads[id] = wl
	}
}

// saveAssignments writes the assignments atomically. A failure is logged and
// does not fail the request: a voting node still has its replica.
func (a *Agent) saveAssignments() {
	if a.assignmentsPath == "" {
		return
	}
	// Held across the snapshot and the write, so an older snapshot cannot
	// replace a newer one.
	a.saveMu.Lock()
	defer a.saveMu.Unlock()

	a.mu.RLock()
	saved := make(map[string]assignment, len(a.revisions))
	for id, revision := range a.revisions {
		saved[id] = assignment{Revision: revision}
	}
	for id, wl := range a.workloads {
		s := saved[id]
		s.Kind, s.Name, s.Ports = wl.Kind, wl.Name(), wl.PortAllocations
		saved[id] = s
	}
	a.mu.RUnlock()

	if err := writeFileAtomic(a.assignmentsPath, saved); err != nil {
		slog.Warn("agent: cannot save assignments", "path", a.assignmentsPath, "err", err)
	}
}

func writeFileAtomic(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "assignments-*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after the rename
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
