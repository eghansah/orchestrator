package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
)

const anonVolume = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

// removalAgent is an agent whose nerdctl is a script that logs every call and
// reports one container mounting one anonymous volume.
func removalAgent(t *testing.T) (*Agent, string, string) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$*" >> "` + logPath + `"
case " $* " in
  *" inspect --type=container "*) echo '[{"Mounts":[{"Type":"volume","Name":"` + anonVolume + `"}]}]' ;;
  *" volume inspect "*) echo '[{"Labels":null}]' ;;
  *" volume ls "*) ;;
  *" ps "*) echo c1 ;;
esac
exit 0
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(data, "stacks", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "stacks", "shop", "docker-compose.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nc, err := nerdctl.NewClient(bin, "test", "", data, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return New(nc, Config{NodeID: "n1"}), logPath, data
}

func removeStack(t *testing.T, a *Agent, keep bool) {
	t.Helper()
	resp, err := a.RemoveWorkload(context.Background(), &gen.RemoveWorkloadRequest{
		WorkloadId: "w1", WorkloadName: "shop", IsStack: true, KeepVolumes: keep,
	})
	if err != nil || !resp.Accepted {
		t.Fatalf("remove = %v, %v", resp, err)
	}
}

// The request's choice reaches nerdctl: volumes go by default and stay with --keep-volumes.
func TestAgentRemovalHonoursKeepVolumes(t *testing.T) {
	a, logPath, _ := removalAgent(t)
	removeStack(t, a, false)
	log, _ := os.ReadFile(logPath)
	if !strings.Contains(string(log), "volume rm -- "+anonVolume) {
		t.Fatalf("the default removal did not delete the anonymous volume:\n%s", log)
	}

	a, logPath, _ = removalAgent(t)
	removeStack(t, a, true)
	log, _ = os.ReadFile(logPath)
	if strings.Contains(string(log), "volume rm") || strings.Contains(string(log), "inspect --type=container") {
		t.Fatalf("a removal that keeps volumes touched them:\n%s", log)
	}
	if !strings.Contains(string(log), " down ") {
		t.Fatalf("the stack was not taken down:\n%s", log)
	}
}
