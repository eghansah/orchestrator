package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// fakeInspectNerdctl answers `inspect` with a container labelled with
// workloadID and hash in the given running state (or "not found" when
// workloadID is empty), and accepts every other command.
func fakeInspectNerdctl(t *testing.T, workloadID, hash string, running bool) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	inspect := `echo 'no such container' >&2; exit 1`
	if workloadID != "" {
		state := "false"
		if running {
			state = "true"
		}
		inspect = `echo '[{"Id":"abc","Name":"web","State":{"Running":` + state + `},"Config":{"Labels":{"` +
			workloadIDLabel + `":"` + workloadID + `","` + specHashLabel + `":"` + hash + `"}}}]'`
	}
	script := `#!/bin/sh
echo "$@" >> "` + log + `"
case " $* " in
  *" inspect "*) ` + inspect + ` ;;
esac
exit 0
`
	bin = filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func TestRunContainerIsIdempotentPerSpecHash(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	spec := types.ContainerSpec{Name: "web", Image: "alpine"}
	cases := []struct {
		name               string
		existingWL, hash   string
		running            bool
		placeHash          string
		wantRun, wantStart bool
	}{
		{"absent", "", "", false, "h1", true, false},
		{"same hash, running", "wl", "h1", true, "h1", false, false},
		{"same hash, stopped", "wl", "h1", false, "h1", false, true},
		{"different hash", "wl", "h0", true, "h1", true, false},
		{"another workload's container", "other", "h1", true, "h1", true, false},
		{"older leader sends no hash", "wl", "h1", true, "", true, false},
	}
	for _, tc := range cases {
		bin, log := fakeInspectNerdctl(t, tc.existingWL, tc.hash, tc.running)
		c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
		if err := c.RunContainer(context.Background(), "wl", tc.placeHash, spec, nil, "", nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := calls(t, log)
		ran := strings.Contains(got, " run -d ")
		started := strings.Contains(got, " start -- web")
		if ran != tc.wantRun || started != tc.wantStart {
			t.Errorf("%s: run=%v start=%v, want run=%v start=%v; calls:\n%s", tc.name, ran, started, tc.wantRun, tc.wantStart, got)
		}
		if ran && tc.placeHash != "" && !strings.Contains(got, "--label "+specHashLabel+"="+tc.placeHash) {
			t.Errorf("%s: new container not labelled with the spec hash; calls:\n%s", tc.name, got)
		}
		if !ran && strings.Contains(got, " rm ") {
			t.Errorf("%s: reused container was removed; calls:\n%s", tc.name, got)
		}
	}
}

// Starting a stopped container restages its secret files first, since a
// reboot clears the tmpfs they live on.
func TestReusedStoppedContainerRestagesSecrets(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if err := verifyTmpfs(secretsRuntimeRoot()); err != nil {
		t.Skipf("secret staging needs tmpfs: %v", err)
	}
	bin, _ := fakeInspectNerdctl(t, "wl", "h1", false)
	c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
	files := []types.ResolvedSecretFile{{Name: "token", Target: "/run/secrets/token", Plaintext: "s3cret"}}
	if err := c.RunContainer(context.Background(), "wl", "h1", types.ContainerSpec{Name: "web", Image: "alpine"}, nil, "", files); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(secretsRuntimeRoot(), "web", "token")); err != nil || string(b) != "s3cret" {
		t.Fatalf("staged secret = %q, %v", b, err)
	}
}
