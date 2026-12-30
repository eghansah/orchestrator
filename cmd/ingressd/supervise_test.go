package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eghansah/orchestrator/internal/ingresscfg"
)

// fakeHAProxy returns a daemon whose HAProxy is a shell script. Each start is
// appended to the returned log.
func fakeHAProxy(t *testing.T, body string) (*daemon, string, chan int) {
	t.Helper()
	dir := t.TempDir()
	bin, calls := filepath.Join(dir, "haproxy"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	exited := make(chan int, 1)
	d := &daemon{
		haproxyBin: bin,
		haproxyCfg: filepath.Join(dir, "haproxy.cfg"),
		certsDir:   filepath.Join(dir, "certs"),
		retryDelay: func(int) time.Duration { return time.Millisecond },
		exit:       func(code int) { exited <- code },
	}
	t.Cleanup(func() { d.stop(syscall.SIGKILL) })
	return d, calls, exited
}

func starts(calls string) []string {
	data, _ := os.ReadFile(calls)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestExitsAfterTenFailedRestarts(t *testing.T) {
	for name, body := range map[string]string{"error": "exit 1", "clean exit": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			d, calls, exited := fakeHAProxy(t, body)
			if err := d.reloadHAProxy(); err != nil {
				t.Fatal(err)
			}
			select {
			case code := <-exited:
				if code != 1 {
					t.Errorf("exit code %d, want 1", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("did not exit")
			}
			if got := len(starts(calls)); got != 1+maxRestarts {
				t.Errorf("started %d times, want %d", got, 1+maxRestarts)
			}
		})
	}
}

func TestExitsWhenHAProxyCannotBeStarted(t *testing.T) {
	d, _, exited := fakeHAProxy(t, "")
	d.haproxyBin = filepath.Join(t.TempDir(), "missing")
	if err := d.reloadHAProxy(); err == nil {
		t.Fatal("want a start error")
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("did not exit")
	}
}

func TestRestartsKilledHAProxy(t *testing.T) {
	d, calls, _ := fakeHAProxy(t, "exec sleep 60")
	if err := d.reloadHAProxy(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, err := os.Stat(calls); return err == nil })
	d.mu.Lock()
	first := d.current
	d.mu.Unlock()
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(starts(calls)) == 2 })
	if !d.running() {
		t.Error("no HAProxy after restart")
	}
}

func TestRejectedConfigKeepsRunningHAProxy(t *testing.T) {
	d, calls, _ := fakeHAProxy(t, `if [ "$1" = -c ]; then exit 1; fi
exec sleep 60`)
	d.apply(ingresscfg.Config{})
	waitFor(t, func() bool { _, err := os.Stat(calls); return err == nil })
	before, err := os.ReadFile(d.haproxyCfg)
	if err != nil {
		t.Fatal(err)
	}
	d.apply(ingresscfg.Config{Backends: []ingresscfg.Backend{{ID: "a", Host: "a.test"}}})
	after, err := os.ReadFile(d.haproxyCfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("rejected config replaced the serving one")
	}
	for _, args := range starts(calls) {
		if strings.Contains(args, "-sf") {
			t.Errorf("reloaded despite rejection: %s", args)
		}
	}
}
