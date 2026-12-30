package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	// maxRestarts is how many times in a row HAProxy is restarted before
	// ingressd exits, leaving the container's restart policy to start afresh.
	maxRestarts = 10
	// stableAfter is how long HAProxy must stay up for the count to start over.
	stableAfter   = 30 * time.Second
	maxRetryDelay = 30 * time.Second
)

// haproxyProc is one HAProxy process, current or still draining.
type haproxyProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once the process has been reaped
}

// reloadHAProxy starts HAProxy, or gracefully replaces the running one.
func (d *daemon) reloadHAProxy() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopping {
		return nil
	}
	err := d.startLocked()
	if err != nil && d.current == nil {
		d.retryLocked()
	}
	return err
}

// running reports whether there is a HAProxy process expected to be serving.
func (d *daemon) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current != nil
}

func (d *daemon) startLocked() error {
	args := []string{"-f", d.haproxyCfg}
	// Name every process still alive: after a failed reload an older one may
	// still hold the listeners with an outdated config.
	if len(d.live) > 0 {
		args = append(args, "-sf")
		for pid := range d.live {
			args = append(args, strconv.Itoa(pid))
		}
	}

	cmd := exec.Command(d.haproxyBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start haproxy: %w", err)
	}

	p := &haproxyProc{cmd: cmd, done: make(chan struct{})}
	if d.live == nil {
		d.live = make(map[int]*haproxyProc)
	}
	d.live[cmd.Process.Pid] = p
	d.current = p
	go d.reap(p, time.Now())

	slog.Info("haproxy started/reloaded", "pid", cmd.Process.Pid)
	return nil
}

// reap waits for p to exit and restarts HAProxy if p was the current process.
// An older process exiting after a reload is expected.
func (d *daemon) reap(p *haproxyProc, started time.Time) {
	err := p.cmd.Wait()
	defer close(p.done)

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.live, p.cmd.Process.Pid)
	if d.stopping || d.current != p {
		return
	}
	d.current = nil
	uptime := time.Since(started)
	slog.Warn("haproxy exited unexpectedly", "err", err, "uptime", uptime.Round(time.Millisecond))
	if uptime >= stableAfter {
		d.failures = 0
	}
	d.retryLocked()
}

// retryLocked schedules a restart, or exits once maxRestarts have failed.
func (d *daemon) retryLocked() {
	if d.retryPending {
		return
	}
	if d.failures >= maxRestarts {
		slog.Error("haproxy will not stay up, exiting", "restarts", d.failures)
		if d.exit != nil {
			d.exit(1)
			return
		}
		os.Exit(1)
	}
	d.failures++
	delay := min(time.Second<<(d.failures-1), maxRetryDelay)
	if d.retryDelay != nil {
		delay = d.retryDelay(d.failures)
	}
	slog.Info("restarting haproxy", "attempt", d.failures, "of", maxRestarts, "in", delay)
	d.retryPending = true
	time.AfterFunc(delay, d.retry)
}

func (d *daemon) retry() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retryPending = false
	// A config reload may have started HAProxy while this was waiting.
	if d.stopping || d.current != nil {
		return
	}
	if err := d.startLocked(); err != nil {
		slog.Error("haproxy restart failed", "err", err)
		d.retryLocked()
	}
}

// stop forwards sig to HAProxy and waits for it to exit.
func (d *daemon) stop(sig os.Signal) {
	d.mu.Lock()
	d.stopping = true
	p := d.current
	d.mu.Unlock()
	if p != nil {
		_ = p.cmd.Process.Signal(sig.(syscall.Signal))
		<-p.done
	}
}
