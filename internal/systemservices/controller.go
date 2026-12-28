// Package systemservices coordinates explicit Start/Stop actions with automatic
// recovery. The desired state is local to a node and survives daemon restarts.
package systemservices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type service struct {
	mu          sync.Mutex
	start, stop func(context.Context) error
}

type Controller struct {
	mu       sync.Mutex
	path     string
	desired  map[string]bool
	services map[string]*service
	failed   map[string]string // last error of each service that is failing
}

func New(dataDir string) (*Controller, error) {
	c := &Controller{path: filepath.Join(dataDir, "system", "services.json"), desired: map[string]bool{}, services: map[string]*service{}}
	data, err := os.ReadFile(c.path)
	if err == nil {
		err = json.Unmarshal(data, &c.desired)
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("load desired system service state: %w", err)
	}
	if c.desired == nil {
		c.desired = map[string]bool{}
	}
	return c, nil
}

func (c *Controller) Register(name string, start, stop func(context.Context) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.services[name] = &service{start: start, stop: stop}
}

func (c *Controller) Has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.services[name] != nil
}

func (c *Controller) Enabled(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	enabled, explicit := c.desired[name]
	return !explicit || enabled
}

func (c *Controller) get(name string) (*service, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.services[name]
	if s == nil {
		return nil, fmt.Errorf("system service %q is not configured on this node", name)
	}
	return s, nil
}

func (c *Controller) set(name string, enabled bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := make(map[string]bool, len(c.desired)+1)
	for key, value := range c.desired {
		next[key] = value
	}
	next[name] = enabled
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(c.path), 0700); err != nil {
		return err
	}
	if err = os.WriteFile(c.path+".tmp", data, 0600); err != nil {
		return err
	}
	if err = os.Rename(c.path+".tmp", c.path); err != nil {
		return err
	}
	c.desired = next
	return nil
}

func (c *Controller) Start(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s, err := c.get(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := c.set(name, true); err != nil {
		return err
	}
	err = s.start(ctx)
	c.record(name, err)
	return err
}

func (c *Controller) Stop(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s, err := c.get(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Persist before touching the runtime, so a failed stop is retried and a
	// daemon restart cannot accidentally turn an intentional Stop into Start.
	if err := c.set(name, false); err != nil {
		return err
	}
	return s.stop(ctx)
}

func (c *Controller) Reconcile(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s, err := c.get(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Enabled(name) {
		err = s.start(ctx)
	} else {
		err = s.stop(ctx)
	}
	c.record(name, err)
	return err
}

func (c *Controller) record(name string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.failed, name)
		return
	}
	if c.failed == nil {
		c.failed = map[string]string{}
	}
	c.failed[name] = err.Error()
}

// Problems says which services could not be brought to their desired state the
// last time it was tried.
func (c *Controller) Problems() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for name, msg := range c.failed {
		out = append(out, "system service "+name+" is failing: "+msg)
	}
	sort.Strings(out)
	return out
}

// Suspend stops each named service's runtime without changing its persisted
// desired state, runs fn, and then restarts only the services whose desired
// state is running — an intentional Stop stays stopped. The services' locks
// are held throughout, so Start, Stop and Reconcile wait for fn. If a stop
// fails, fn is not run. Restart failures are returned and the Run loop keeps
// retrying them.
func (c *Controller) Suspend(ctx context.Context, names []string, fn func() error) error {
	names = append([]string(nil), names...)
	sort.Strings(names) // fixed lock order
	held := make([]*service, 0, len(names))
	defer func() {
		for _, s := range held {
			s.mu.Unlock()
		}
	}()
	for _, name := range names {
		s, err := c.get(name)
		if err != nil {
			return err
		}
		s.mu.Lock()
		held = append(held, s)
		stopCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err = s.stop(stopCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("suspend %s: %w", name, err)
		}
	}
	errs := []error{fn()}
	for i, name := range names {
		if !c.Enabled(name) {
			continue
		}
		startCtx, cancel := context.WithTimeout(ctx, time.Minute)
		if err := held[i].start(startCtx); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", name, err))
		}
		cancel()
	}
	return errors.Join(errs...)
}

func (c *Controller) Run(ctx context.Context, name string, delay, interval time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := c.Reconcile(ctx, name); err != nil {
			slog.Error("system service reconciliation failed", "service", name, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
