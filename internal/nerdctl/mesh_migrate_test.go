package nerdctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeMeshRuntime is a stateful fake nerdctl: the mesh network lives in files
// under state, and every invocation is appended to state/log.
type fakeMeshRuntime struct {
	t      *testing.T
	state  string
	client *Client
}

const fakeMeshScript = `#!/bin/sh
S=%STATE%
echo "$*" >> $S/log
case " $* " in
  *" network inspect --mode native "*)
    [ -f $S/net ] || { echo "network mesh0 not found" >&2; exit 1; }
    printf '[{"CNI":%s,"File":"%s"}]' "$(cat $S/conflist)" "$S/conflist" ;;
  *" network inspect "*)
    [ -f $S/net ] || { echo "Error: network mesh0 not found" >&2; exit 1; }
    printf '[{"Name":"mesh0","IPAM":{"Config":[{"Subnet":"%s","Gateway":"100.64.1.1"}]}}]' "$(cat $S/subnet)" ;;
  *" network rm "*) rm -f $S/net $S/conflist ;;
  *" network create "*)
    for a in "$@"; do [ "$prev" = "--subnet" ] && echo "$a" > $S/subnet; prev=$a; done
    echo '{"plugins":[{"type":"bridge","bridge":"br-new","mtu":1380,"ipam":{"routes":[]}}]}' > $S/conflist
    touch $S/net ;;
  *" ps -a "*) cat $S/ps 2>/dev/null ;;
  *" inspect --type=container "*) cat $S/inspect ;;
  *" volume inspect "*) echo '[{"Labels":null}]' ;;
  *" volume ls "*) echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ;;
  *" compose "*" up "*) [ -f $S/compose-fail ] && { echo "compose up failed" >&2; exit 1; } ;;
esac
exit 0
`

func newFakeMeshRuntime(t *testing.T) *fakeMeshRuntime {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(binary, []byte(strings.ReplaceAll(fakeMeshScript, "%STATE%", state)), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fakeMeshRuntime{t: t, state: state}
	f.client = &Client{binary: binary, dataDir: filepath.Join(dir, "data")}
	return f
}

func (f *fakeMeshRuntime) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.state, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeMeshRuntime) remove(name string) { _ = os.Remove(filepath.Join(f.state, name)) }

func (f *fakeMeshRuntime) log() string {
	data, _ := os.ReadFile(filepath.Join(f.state, "log"))
	return string(data)
}

// drifted installs mesh0 on the wrong subnet and without the mesh route.
func (f *fakeMeshRuntime) drifted() {
	f.write("net", "")
	f.write("subnet", "100.64.9.0/24")
	f.write("conflist", `{"plugins":[{"type":"bridge","bridge":"br-old","mtu":1380,"ipam":{"routes":[]}}]}`)
}

var testSpec = MeshNetworkSpec{Name: "mesh0", Subnet: "100.64.1.0/24", Gateway: "100.64.1.1", MeshCIDR: "100.64.0.0/10", MTU: 1380}

const attachedPS = `{"ID":"w1","Names":"web"}
{"ID":"c1","Names":"shop-api-1"}
{"ID":"i1","Names":"ingressd"}
{"ID":"m1","Names":"manual"}
`

const attachedInspect = `[
 {"Id":"w1","Name":"web","Mounts":[{"Type":"volume","Name":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"Config":{"Labels":{"orchestrator.workload-id":"wl-web","nerdctl/networks":"[\"bridge\",\"mesh0\"]"}}},
 {"Id":"c1","Name":"shop-api-1","Config":{"Labels":{"com.docker.compose.project":"shop","nerdctl/networks":"[\"mesh0\"]"}}},
 {"Id":"i1","Name":"ingressd","Config":{"Labels":{"orchestrator.system-service":"ingressd","nerdctl/networks":"[\"bridge\",\"mesh0\"]"}}},
 {"Id":"m1","Name":"manual","Config":{"Labels":{"nerdctl/networks":"[\"mesh0\"]"}}}
]`

func TestDriftAfterInitialSuccessIsDetected(t *testing.T) {
	f := newFakeMeshRuntime(t)
	ctx := context.Background()
	if err := f.client.EnsureMeshNetwork(ctx, testSpec, MeshMigrationHooks{}); err != nil {
		t.Fatal(err)
	}
	if exists, drift, err := f.client.CheckMeshNetwork(ctx, testSpec); err != nil || !exists || len(drift) != 0 {
		t.Fatalf("fresh network: exists=%v drift=%v err=%v", exists, drift, err)
	}
	// The conflist loses its route (e.g. recreated by hand).
	f.write("conflist", `{"plugins":[{"type":"bridge","bridge":"br-new","mtu":1500,"ipam":{"routes":[]}}]}`)
	_, drift, err := f.client.CheckMeshNetwork(ctx, testSpec)
	if err != nil || len(drift) != 2 || !strings.Contains(strings.Join(drift, ";"), "route 100.64.0.0/10 via 100.64.1.1 missing") ||
		!strings.Contains(strings.Join(drift, ";"), "MTU is 1500") {
		t.Fatalf("drift = %v err = %v", drift, err)
	}
	// And the network being deleted is noticed and repaired.
	f.remove("net")
	if err := f.client.EnsureMeshNetwork(ctx, testSpec, MeshMigrationHooks{}); err != nil {
		t.Fatal(err)
	}
	if _, drift, _ := f.client.CheckMeshNetwork(ctx, testSpec); len(drift) != 0 {
		t.Fatalf("not repaired: %v", drift)
	}
}

func TestMigrationPreflightBlockedLeavesWorkloadsIntact(t *testing.T) {
	f := newFakeMeshRuntime(t)
	f.drifted()
	f.write("ps", attachedPS)
	f.write("inspect", attachedInspect)
	suspended := false
	err := f.client.EnsureMeshNetwork(context.Background(), testSpec, MeshMigrationHooks{
		SuspendSystem: func(context.Context, []string, func() error) error { suspended = true; return nil },
	})
	if !errors.Is(err, ErrMeshMigrationBlocked) || !strings.Contains(err.Error(), "manual") {
		t.Fatalf("err = %v", err)
	}
	for _, line := range strings.Split(f.log(), "\n") {
		if strings.Contains(line, " rm ") || strings.Contains(line, " stop ") || strings.Contains(line, "network create") {
			t.Fatalf("blocked migration changed the runtime: %q", line)
		}
	}
	if suspended {
		t.Fatal("system services suspended for a blocked migration")
	}
	if pending, _ := f.client.PendingCompose(); len(pending) != 0 {
		t.Fatalf("blocked migration recorded recovery: %v", pending)
	}
}

func TestMigrationSuspendsSystemServicesAndResumesComposeRecovery(t *testing.T) {
	f := newFakeMeshRuntime(t)
	f.drifted()
	f.write("ps", strings.ReplaceAll(attachedPS, `{"ID":"m1","Names":"manual"}`+"\n", ""))
	f.write("inspect", strings.Replace(attachedInspect, `,
 {"Id":"m1","Name":"manual","Config":{"Labels":{"nerdctl/networks":"[\"mesh0\"]"}}}`, "", 1))
	f.write("compose-fail", "")
	stackDir := filepath.Join(f.client.dataDir, "stacks", "shop")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "docker-compose.yml"), []byte("services:\n  api:\n    image: alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.client.SetMeshNetwork("mesh0")
	var suspended []string
	desired := map[string]string{"shop": "wl-shop"}
	workloadID := func(p string) (string, bool) { id, ok := desired[p]; return id, ok }
	err := f.client.EnsureMeshNetwork(context.Background(), testSpec, MeshMigrationHooks{
		WorkloadID: workloadID,
		SuspendSystem: func(_ context.Context, names []string, fn func() error) error {
			suspended = names
			if strings.Contains(f.log(), "network rm") {
				t.Error("network removed before system services were suspended")
			}
			return fn()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(suspended, []string{"ingressd"}) {
		t.Fatalf("suspended = %v", suspended)
	}
	if f.client.meshNet() != "" {
		t.Fatal("attachment left enabled during/after migration; caller re-enables it")
	}
	log := f.log()
	for _, want := range []string{"rm -- web", "rm -- shop-api-1", "network rm -- mesh0", "--subnet 100.64.1.0/24"} {
		if !strings.Contains(log, want) {
			t.Errorf("log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "rm -- ingressd") {
		t.Error("ingressd removed directly instead of through its controller")
	}
	// These containers are placed again, so their volumes are not this
	// migration's to delete (web mounts an anonymous one in this fixture).
	if strings.Contains(log, "volume rm") {
		t.Errorf("the migration deleted a volume:\n%s", log)
	}
	if _, drift, _ := f.client.CheckMeshNetwork(context.Background(), testSpec); len(drift) != 0 {
		t.Fatalf("rebuilt network drifted: %v", drift)
	}

	// Recovery fails and stays pending, a daemon restart (fresh client on
	// the same data dir) resumes it, and success clears it.
	if pending, err := f.client.RecoverPendingCompose(context.Background(), workloadID); err == nil || !slices.Equal(pending, []string{"shop"}) {
		t.Fatalf("failed re-up: pending=%v err=%v", pending, err)
	}
	restarted := &Client{binary: f.client.binary, dataDir: f.client.dataDir}
	f.remove("compose-fail")
	if pending, err := restarted.RecoverPendingCompose(context.Background(), workloadID); err != nil || len(pending) != 0 {
		t.Fatalf("resumed re-up: pending=%v err=%v", pending, err)
	}
	data, _ := os.ReadFile(filepath.Join(stackDir, "docker-compose.yml"))
	if !strings.Contains(string(data), "orchestrator.workload-id=wl-shop") {
		t.Fatalf("re-up did not add the identity label:\n%s", data)
	}
}

func TestComposeRecoveryDroppedWhenNoLongerDesired(t *testing.T) {
	f := newFakeMeshRuntime(t)
	f.client.pendingMu.Lock()
	if err := f.client.updatePendingCompose(func(p map[string]string) { p["gone"] = "wl-gone" }); err != nil {
		t.Fatal(err)
	}
	f.client.pendingMu.Unlock()
	pending, err := f.client.RecoverPendingCompose(context.Background(), func(string) (string, bool) { return "", false })
	if err != nil || len(pending) != 0 || strings.Contains(f.log(), "compose") {
		t.Fatalf("pending=%v err=%v log=%q", pending, err, f.log())
	}
}

func TestIsNetworkNotFoundRecognisesEveryNerdctlWording(t *testing.T) {
	for _, msg := range []string{
		`network "mesh0" not found`,
		"Error: no such network: mesh0",
		// nerdctl 2.x, as seen in the wild:
		`exit status 1: time="2026-12-18T20:48:38Z" level=error msg="no network found matching: mesh0"` + "\n" +
			`time="2026-12-18T20:48:38Z" level=fatal msg="unable to find any network matching the provided request"`,
	} {
		if !isNetworkNotFound(errors.New(msg)) {
			t.Errorf("not recognised as a missing network: %s", msg)
		}
	}
	for _, msg := range []string{"permission denied", "cannot connect to containerd", "exit status 1: timeout"} {
		if isNetworkNotFound(errors.New(msg)) {
			t.Errorf("a real failure was taken for a missing network: %s", msg)
		}
	}
}
