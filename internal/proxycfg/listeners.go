package proxycfg

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// ListenerState is one service port proxyd should be serving.
type ListenerState struct {
	Addr     string   `json:"addr"` // ip:port proxyd binds
	Service  string   `json:"service"`
	Ready    bool     `json:"ready"`
	Backends []string `json:"backends,omitempty"`
	// Error is the last bind failure while the listener is not ready.
	Error string `json:"error,omitempty"`
	// Attempts counts failed binds since the listener was last ready.
	Attempts int       `json:"attempts,omitempty"`
	Since    time.Time `json:"since"` // when Ready or Error last changed
}

// ListenerStatus is proxyd's view of its service listeners, written next to
// config.json so diagnostics can read it without talking to the process.
type ListenerStatus struct {
	UpdatedAt time.Time       `json:"updated_at"`
	PID       int             `json:"pid"`
	Listeners []ListenerState `json:"listeners"`
}

// StatusStaleAfter is how old a status file may be before the proxyd that
// wrote it is presumed not running. proxyd refreshes it at least every 15 s.
const StatusStaleAfter = time.Minute

// Stale reports whether the status has not been refreshed recently.
func (s *ListenerStatus) Stale(now time.Time) bool {
	return now.Sub(s.UpdatedAt) > StatusStaleAfter
}

// NotReady returns the listeners that are not accepting connections.
func (s *ListenerStatus) NotReady() []ListenerState {
	var out []ListenerState
	for _, l := range s.Listeners {
		if !l.Ready {
			out = append(out, l)
		}
	}
	return out
}

// StatusPath is the status file next to the config file at configPath.
func StatusPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "listeners.json")
}

// StatusPathFor is StatusPath for a node data directory.
func StatusPathFor(dataDir string) string { return StatusPath(ConfigPath(dataDir)) }

// WriteListenerStatus atomically replaces the status file at path.
func WriteListenerStatus(path string, st ListenerStatus) error {
	slices.SortFunc(st.Listeners, func(a, b ListenerState) int {
		switch {
		case a.Addr < b.Addr:
			return -1
		case a.Addr > b.Addr:
			return 1
		}
		return 0
	})
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadListenerStatus loads the status file at path. It returns nil, nil when
// there is none, which means proxyd has never run on this node.
func ReadListenerStatus(path string) (*ListenerStatus, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st ListenerStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}
