package nerdctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const staleID = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

func TestRemoveStale(t *testing.T) {
	stopped := `[{"Id":"` + staleID + `","State":{"Running":false},"Mounts":[]}]`
	startErr := errors.New("runc create failed: container with given ID already exists")
	if !staleContainer.MatchString(startErr.Error()) ||
		!staleContainer.MatchString("open /x/etchosts/ns/abc/hosts: no such file or directory") ||
		staleContainer.MatchString("listen tcp 127.0.0.1:80: bind: address already in use") {
		t.Fatal("pattern does not pick out stale containers")
	}

	run := func(t *testing.T, inspect string, cgroup string) (error, string) {
		t.Helper()
		old := procDir
		procDir = t.TempDir()
		t.Cleanup(func() { procDir = old })
		if cgroup != "" {
			if err := os.MkdirAll(filepath.Join(procDir, "42"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(procDir, "42", "cgroup"), []byte(cgroup), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		r := newVolumeRuntime(t, inspect, anonA)
		c := &Client{binary: r.bin, namespace: "ns"}
		err := c.removeStale(context.Background(), "db", startErr)
		calls, _ := os.ReadFile(filepath.Join(r.dir, "calls.log"))
		return err, string(calls)
	}

	err, calls := run(t, stopped, "")
	if err != nil || !strings.Contains(calls, "rm -f -- db") {
		t.Fatalf("stale container: %v\n%s", err, calls)
	}
	err, calls = run(t, stopped, "0::/user.slice/nerdctl-"+staleID+".scope\n")
	if err == nil || !strings.Contains(err.Error(), "[42]") || strings.Contains(calls, "rm -f") {
		t.Fatalf("orphaned process: %v\n%s", err, calls)
	}
	anonymous := `[{"Id":"` + staleID + `","State":{"Running":false},"Mounts":[{"Type":"volume","Name":"` + anonA + `"}]}]`
	err, calls = run(t, anonymous, "")
	if err == nil || !strings.Contains(err.Error(), "anonymous") || strings.Contains(calls, "rm -f") {
		t.Fatalf("anonymous volume: %v\n%s", err, calls)
	}
}

// After an upgrade moved the data root, an old container's anonymous volume
// cannot be looked up. It still holds data, so the container must be kept.
func TestRemoveStaleKeepsUnreadableAnonymousVolume(t *testing.T) {
	old := procDir
	procDir = t.TempDir()
	t.Cleanup(func() { procDir = old })
	r := newVolumeRuntime(t, `[{"Id":"`+staleID+`","State":{"Running":false},"Mounts":[{"Type":"volume","Name":"`+anonA+`"}]}]`)
	r.set(t, "missing", anonA+"\n")
	c := &Client{binary: r.bin, namespace: "ns"}
	err := c.removeStale(context.Background(), "db", errors.New("container with given ID already exists"))
	calls, _ := os.ReadFile(filepath.Join(r.dir, "calls.log"))
	if err == nil || !strings.Contains(err.Error(), anonA) || strings.Contains(string(calls), "rm -f") {
		t.Fatalf("container with unreadable volume removed: %v\n%s", err, calls)
	}
}
