package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/systemservices"
)

func fakeSystemRuntime(t *testing.T) (config, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "runtime-state")
	calls := filepath.Join(dir, "calls")
	t.Setenv("SERVICE_TEST_STATE", state)
	t.Setenv("SERVICE_TEST_CALLS", calls)
	t.Setenv("SERVICE_TEST_RECORD", "")
	t.Setenv("SERVICE_TEST_INSPECT_ERROR", "")
	t.Setenv("SERVICE_TEST_RM_ERROR", "")
	t.Setenv("SERVICE_TEST_START_ERROR", "")
	binary := filepath.Join(dir, "nerdctl")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$SERVICE_TEST_CALLS"
case " $* " in
  *" inspect "*)
    if [ -n "$SERVICE_TEST_INSPECT_ERROR" ]; then echo "$SERVICE_TEST_INSPECT_ERROR" >&2; exit 1; fi
    if [ -f "$SERVICE_TEST_STATE" ]; then cat "$SERVICE_TEST_STATE"; else echo 'no such container' >&2; exit 1; fi
    ;;
  *" pull "*) exit 0 ;;
  *" start "*)
    if [ -n "$SERVICE_TEST_START_ERROR" ]; then echo 'stale runtime network' >&2; exit 1; fi
    printf 'running\n' > "$SERVICE_TEST_STATE"
    ;;
  *" stop "*) printf 'exited\n' > "$SERVICE_TEST_STATE" ;;
  *" rm "*)
    if [ -n "$SERVICE_TEST_RM_ERROR" ]; then echo 'cleanup failed' >&2; exit 1; fi
    if [ "$(cat "$SERVICE_TEST_STATE" 2>/dev/null)" = restarting ]; then
      case " $* " in *" rm -f "*) ;; *) echo 'container is restarting' >&2; exit 1 ;; esac
    fi
    rm -f "$SERVICE_TEST_STATE"
    ;;
  *" run "*)
    if [ -n "$SERVICE_TEST_RECORD" ] && [ -f "$SERVICE_TEST_RECORD" ]; then
      printf 'name-store error\nname "ingressd" is already used by ID "%s"\n' "$(cat "$SERVICE_TEST_RECORD")" >&2
      exit 1
    fi
    if [ -f "$SERVICE_TEST_STATE" ]; then echo 'name ingressd is already in use' >&2; exit 1; fi
    printf 'running\n' > "$SERVICE_TEST_STATE"
    echo new-container-id
    ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "containerd.sock")
	if err := os.WriteFile(socket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "nerdctl-store")
	toml := filepath.Join(dir, "nerdctl.toml")
	if err := os.WriteFile(toml, []byte(fmt.Sprintf("data_root = %q\n", root)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NERDCTL_TOML", toml)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(socket)))[:8]
	record := filepath.Join(root, hash, "names", "orchestrator", "ingressd")
	cfg := config{nerdctlBin: binary, namespace: "orchestrator", containerdAddr: socket, dataDir: dir, registryAddr: "127.0.0.1:9999", ingressdHTTP: "127.0.0.1:10000", ingressdHTTPS: "127.0.0.1:8443", ingressdImageTag: "ingressd:test", ingressdImageDigest: "sha256:0123"}
	return cfg, state, calls, record
}

func TestIngressLifecycleStopCleansAndStartCreatesMissingContainer(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	marker := filepath.Join(cfg.dataDir, "ingress", "config.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("keep this configuration"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := systemservices.New(cfg.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	c.Register("ingressd", func(ctx context.Context) error { return reconcileIngressd(ctx, cfg, true) }, func(ctx context.Context) error { return stopSystemContainer(ctx, cfg, "ingressd") })
	if err := c.Stop(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("Stop left runtime container behind")
	}
	if err := c.Reconcile(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("recovery resurrected stopped service")
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "keep this configuration" {
		t.Fatal("Stop changed bind-mounted configuration")
	}
	if err := c.Start(context.Background(), "ingressd"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(state); err != nil || strings.TrimSpace(string(got)) != "running" {
		t.Fatal("Start did not recreate missing container")
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"stop ingressd", "rm -f ingressd", "run -d --name ingressd", "127.0.0.1:9999/ingressd@sha256:0123", "-p 127.0.0.1:10000:80", "--network bridge --network mesh0"} {
		if !strings.Contains(string(log), expected) {
			t.Errorf("runtime calls missing %q: %s", expected, log)
		}
	}
}

func TestReconcileRestartsUnchangedStoppedContainerWithoutDuplicateRun(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	if err := os.WriteFile(state, []byte("exited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeIngressdState(cfg.dataDir, ingressdState{RegistryAddr: cfg.registryAddr, HTTPBind: cfg.ingressdHTTP, HTTPSBind: cfg.ingressdHTTPS, ImageDigest: cfg.ingressdImageDigest, MeshAttached: true}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileIngressd(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "start ingressd") || strings.Contains(string(log), "run -d") {
		t.Fatalf("unexpected restart calls: %s", log)
	}
}

func TestReconcileRecreatesExitedIngressdWhenStartFailsAfterReboot(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	if err := os.WriteFile(state, []byte("exited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeIngressdState(cfg.dataDir, ingressdState{RegistryAddr: cfg.registryAddr, HTTPBind: cfg.ingressdHTTP, HTTPSBind: cfg.ingressdHTTPS, ImageDigest: cfg.ingressdImageDigest, MeshAttached: true}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERVICE_TEST_START_ERROR", "true")
	if err := reconcileIngressd(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(state); err != nil || strings.TrimSpace(string(got)) != "running" {
		t.Fatalf("ingressd was not recreated: state=%q err=%v", got, err)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"start ingressd", "rm -f ingressd", "run -d --name ingressd"} {
		if !strings.Contains(string(log), call) {
			t.Errorf("missing %q in calls: %s", call, log)
		}
	}
}

func TestStopRemovesRestartingIngressd(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	if err := os.WriteFile(state, []byte("restarting\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := stopSystemContainer(context.Background(), cfg, "ingressd"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("restarting ingressd remains: %v", err)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "rm -f ingressd") {
		t.Fatalf("force removal was not used: %s", log)
	}
}

func TestReconcileBacksUpOrphanAndRetriesCreationOnce(t *testing.T) {
	cfg, state, calls, record := fakeSystemRuntime(t)
	if err := os.MkdirAll(filepath.Dir(record), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(strings.Repeat("a", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERVICE_TEST_RECORD", record)
	if err := reconcileIngressd(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(state); err != nil || strings.TrimSpace(string(got)) != "running" {
		t.Fatal("orphan repair did not recover creation")
	}
	log, _ := os.ReadFile(calls)
	if strings.Count(string(log), "run -d --name ingressd") != 2 {
		t.Fatalf("expected exactly one creation retry: %s", log)
	}
}

func TestReconcileDoesNotCreateAfterInspectionOrCleanupFailure(t *testing.T) {
	for _, mode := range []string{"inspect", "cleanup"} {
		t.Run(mode, func(t *testing.T) {
			cfg, state, calls, _ := fakeSystemRuntime(t)
			if mode == "inspect" {
				t.Setenv("SERVICE_TEST_INSPECT_ERROR", "containerd socket permission denied")
			} else {
				if err := os.WriteFile(state, []byte("exited\n"), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("SERVICE_TEST_RM_ERROR", "true")
			}
			if err := reconcileIngressd(context.Background(), cfg, true); err == nil {
				t.Fatal("runtime failure hidden")
			}
			log, _ := os.ReadFile(calls)
			if strings.Contains(string(log), "run -d") {
				t.Fatalf("creation attempted despite runtime failure: %s", log)
			}
		})
	}
}

func TestReconcileIngressdProxyProtocol(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	if err := os.WriteFile(state, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A container started without the flag must be replaced when it is turned on.
	if err := writeIngressdState(cfg.dataDir, ingressdState{RegistryAddr: cfg.registryAddr, HTTPBind: cfg.ingressdHTTP, HTTPSBind: cfg.ingressdHTTPS, ImageDigest: cfg.ingressdImageDigest, MeshAttached: true}); err != nil {
		t.Fatal(err)
	}
	cfg.ingressdProxyProtocol = true
	if err := reconcileIngressd(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{"run -d --name ingressd", "--certs-dir /data/ingress/certs --proxy-protocol"} {
		if !strings.Contains(string(log), call) {
			t.Errorf("missing %q in calls: %s", call, log)
		}
	}
	if st, ok := readIngressdState(cfg.dataDir); !ok || !st.ProxyProtocol {
		t.Fatalf("state does not record the PROXY protocol: %+v", st)
	}
}

// Each address gets its own port mapping; one the host does not have yet is
// left out, and the container is replaced once it appears.
func TestReconcileIngressdSeveralAddresses(t *testing.T) {
	cfg, state, calls, _ := fakeSystemRuntime(t)
	if err := os.WriteFile(state, []byte("running\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.ingressdHTTP = "127.0.0.1:10000,192.0.2.9:10000"
	cfg.ingressdHTTPS = "127.0.0.1:10001,192.0.2.9:10001"
	present := false
	old := hostHasAddr
	hostHasAddr = func(a string) bool { return present || !strings.HasPrefix(a, "192.0.2.") }
	defer func() { hostHasAddr = old }()

	reconcile := func() string {
		t.Helper()
		if err := os.WriteFile(calls, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := reconcileIngressd(context.Background(), cfg, false); err != nil {
			t.Fatal(err)
		}
		log, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return string(log)
	}

	log := reconcile()
	if !strings.Contains(log, "-p 127.0.0.1:10000:80 -p 127.0.0.1:10001:443") || strings.Contains(log, "192.0.2.9") {
		t.Fatalf("absent address not left out: %s", log)
	}
	if log := reconcile(); strings.Contains(log, "run -d") {
		t.Fatalf("replaced while the address is still absent: %s", log)
	}
	present = true
	log = reconcile()
	if want := "-p 127.0.0.1:10000:80 -p 192.0.2.9:10000:80 -p 127.0.0.1:10001:443 -p 192.0.2.9:10001:443"; !strings.Contains(log, want) {
		t.Fatalf("want %q in: %s", want, log)
	}
}
