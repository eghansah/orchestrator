package logforward

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// position is what survives a restart. The container's own log is the durable
// buffer: forwarding resumes from the last line the destination accepted.
type position struct {
	Since   time.Time            `json:"since"`   // forwarding first enabled; nothing older is sent
	Cursors map[string]time.Time `json:"cursors"` // container ID → newest delivered line
}

// Manager keeps one tail per container on this node.
type Manager struct {
	fwd  *Forwarder
	src  Follower
	node string
	path string

	ctx    context.Context // parent of every tail
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	pos   position
	dirty bool
	tails map[string]context.CancelFunc
}

// NewManager returns a Manager keeping its delivery positions under dir.
func NewManager(sink Sink, src Follower, node, dir string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{
		fwd:   New(sink),
		src:   src,
		node:  node,
		path:  filepath.Join(dir, "position.json"),
		tails: make(map[string]context.CancelFunc),
	}
	data, err := os.ReadFile(m.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &m.pos); err != nil {
			log.Printf("logforward: ignoring unreadable %s: %v", m.path, err)
			m.pos = position{}
		}
	}
	if m.pos.Since.IsZero() {
		m.pos.Since, m.dirty = time.Now(), true
	}
	if m.pos.Cursors == nil {
		m.pos.Cursors = make(map[string]time.Time)
	}
	m.fwd.delivered = m.delivered
	m.ctx, m.cancel = context.WithCancel(context.Background())
	if err := m.save(); err != nil {
		return nil, fmt.Errorf("save log position: %w", err)
	}
	return m, nil
}

// Sync starts tails for new containers and stops those of removed ones.
// containers must be the complete list for this node.
func (m *Manager) Sync(containers []types.ActualContainer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return
	}
	present := make(map[string]bool, len(containers))
	for _, c := range containers {
		present[c.ContainerID] = true
		if m.tails[c.ContainerID] != nil {
			continue
		}
		since := m.pos.Since
		if t, ok := m.pos.Cursors[c.ContainerID]; ok {
			since = t
		}
		labels := map[string]string{"node": m.node, "container": c.Name}
		if c.WorkloadID != "" {
			labels["workload_id"] = c.WorkloadID
		}
		ctx, cancel := context.WithCancel(m.ctx)
		m.tails[c.ContainerID] = cancel
		m.wg.Go(func() { tail(ctx, m.src, m.fwd.Add, c.ContainerID, labels, since) })
	}
	for id, cancel := range m.tails {
		if !present[id] {
			cancel()
			delete(m.tails, id)
		}
	}
	for id := range m.pos.Cursors {
		if !present[id] {
			delete(m.pos.Cursors, id)
			m.dirty = true
		}
	}
}

// Run delivers logs until ctx is cancelled, then stops the tails, flushes
// what is queued and saves the delivery positions.
func (m *Manager) Run(ctx context.Context) {
	fwdCtx, stopFwd := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.fwd.Run(fwdCtx)
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var dropped uint64
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			if err := m.save(); err != nil {
				log.Printf("logforward: save position: %v", err)
			}
			if n := m.fwd.Dropped(); n > dropped {
				log.Printf("logforward: dropped %d lines (%d total)", n-dropped, n)
				dropped = n
			}
		}
	}

	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
	stopFwd() // after the tails, so the flush sees their last lines
	<-done
	if err := m.save(); err != nil {
		log.Printf("logforward: save position: %v", err)
	}
}

func (m *Manager) delivered(batch []Entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range batch {
		// Only containers still tailed: a removed one must not come back.
		if m.tails[e.Source] != nil && e.Time.After(m.pos.Cursors[e.Source]) {
			m.pos.Cursors[e.Source] = e.Time
			m.dirty = true
		}
	}
}

func (m *Manager) save() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.dirty {
		return nil
	}
	data, err := json.Marshal(m.pos)
	if err != nil {
		return err
	}
	if err := os.WriteFile(m.path+".tmp", data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(m.path+".tmp", m.path); err != nil {
		return err
	}
	m.dirty = false
	return nil
}
