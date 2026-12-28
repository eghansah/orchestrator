package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	anonA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	anonB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	labeled = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// volumeRuntime is a nerdctl that keeps a list of volumes, so a test sees what a
// removal deleted and what it left.
type volumeRuntime struct {
	bin, dir string
}

func newVolumeRuntime(t *testing.T, mountsJSON string, volumes ...string) *volumeRuntime {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("volumes", strings.Join(volumes, "\n")+"\n")
	write("inspect.json", mountsJSON)
	write("labeled", labeled+"\nkeepme\n")
	write("stuck", "")
	write("ps", "")
	write("downexit", "0")
	script := `#!/bin/sh
D="` + dir + `"
echo "$*" >> "$D/calls.log"
while [ "$1" = "--namespace" ] || [ "$1" = "--address" ]; do shift 2; done
for a in "$@"; do last="$a"; done
case "$1" in
  inspect) [ -s "$D/inspect.json" ] || exit 1; cat "$D/inspect.json" ;;
  ps) cat "$D/ps" ;;
  stop|rm) exit 0 ;;
  network) exit 0 ;;
  compose)
    for a in "$@"; do
      if [ "$a" = down ]; then
        if [ "$(cat "$D/downexit")" != 0 ]; then echo "down failed" >&2; exit 1; fi
        exit 0
      fi
    done
    exit 0 ;;
  volume)
    case "$2" in
      ls) cat "$D/volumes" ;;
      inspect)
        if grep -qx "$last" "$D/missing" 2>/dev/null; then echo "no such volume" >&2; exit 1; fi
        if grep -qx "$last" "$D/labeled"; then
          echo '[{"Name":"'"$last"'","Labels":{"com.docker.compose.project":"p"}}]'
        else
          echo '[{"Name":"'"$last"'","Labels":null}]'
        fi ;;
      rm)
        if grep -qx "$last" "$D/stuck"; then echo "volume is in use" >&2; exit 1; fi
        grep -vx "$last" "$D/volumes" > "$D/volumes.new"; mv "$D/volumes.new" "$D/volumes" ;;
    esac ;;
esac
exit 0
`
	bin := filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &volumeRuntime{bin: bin, dir: dir}
}

func (r *volumeRuntime) set(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *volumeRuntime) volumes(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, "volumes"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (r *volumeRuntime) log(t *testing.T) string {
	return calls(t, filepath.Join(r.dir, "calls.log"))
}

func (r *volumeRuntime) client(t *testing.T) *Client {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	return &Client{binary: r.bin, namespace: "test", dataDir: t.TempDir()}
}

func fastVolumeWait(t *testing.T) {
	old := volumeWait
	volumeWait = 400 * time.Millisecond
	t.Cleanup(func() { volumeWait = old })
}

// A container that mounts an anonymous volume, a named one, a labelled one with
// an anonymous-looking name, and a host path.
var mounts = `[{"Mounts":[
 {"Type":"volume","Name":"` + anonA + `"},
 {"Type":"volume","Name":"keepme"},
 {"Type":"volume","Name":"` + labeled + `"},
 {"Type":"bind","Name":"","Source":"/srv"}]}]`

func TestRemovingAWorkloadDeletesItsAnonymousVolumesOnly(t *testing.T) {
	r := newVolumeRuntime(t, mounts, anonA, "keepme", labeled, anonB)
	if err := r.client(t).RemoveContainer(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(r.volumes(t), " ")
	// anonB belongs to some other container, and keepme and the labelled volume
	// were made on purpose; only anonA goes.
	if strings.Contains(got, anonA) || !strings.Contains(got, "keepme") || !strings.Contains(got, labeled) || !strings.Contains(got, anonB) {
		t.Fatalf("volumes left: %s", got)
	}
	log := r.log(t)
	if strings.Contains(log, "volume rm -- keepme") || strings.Contains(log, "volume rm -- "+labeled) || strings.Contains(log, "volume rm -- "+anonB) {
		t.Fatalf("removed a volume that was not the container's:\n%s", log)
	}
	// The volumes were noted before the container went.
	if strings.Index(log, "inspect --type=container") > strings.Index(log, " rm -- web") {
		t.Fatalf("noted the volumes after removing the container:\n%s", log)
	}
}

func TestAVolumeThatWillNotGoDoesNotFailTheRemoval(t *testing.T) {
	fastVolumeWait(t)
	r := newVolumeRuntime(t, mounts, anonA, "keepme")
	r.set(t, "stuck", anonA+"\n")
	// The container is gone, and its volume cannot be found again, so a retry
	// would have nothing to retry: the removal succeeds and the volume is logged.
	if err := r.client(t).RemoveContainer(context.Background(), "web"); err != nil {
		t.Fatalf("a stuck volume failed the removal: %v", err)
	}
	if got := r.volumes(t); len(got) != 2 {
		t.Fatalf("volumes = %v", got)
	}
	if n := strings.Count(r.log(t), "volume rm -- "+anonA); n < 2 {
		t.Errorf("tried to remove the stuck volume %d times, want it retried", n)
	}
}

func TestRemovalWithoutReadableMountsStillRemovesTheContainer(t *testing.T) {
	r := newVolumeRuntime(t, "", anonA)
	if err := r.client(t).RemoveContainer(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	if got := r.volumes(t); len(got) != 1 {
		t.Fatalf("volumes were touched without being noted: %v", got)
	}
}

// The mesh migration removes containers that are placed again, and their
// volumes are not the migration's to delete.
func TestMeshMigrationRemovalKeepsVolumes(t *testing.T) {
	r := newVolumeRuntime(t, mounts, anonA)
	if err := r.client(t).removeContainer(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	if got := r.volumes(t); len(got) != 1 {
		t.Fatalf("a recreated container lost its volume: %v", got)
	}
}

func TestStackRemovalDeletesServiceAnonymousVolumes(t *testing.T) {
	r := newVolumeRuntime(t, mounts, anonA, "keepme", labeled)
	r.set(t, "ps", "web1\nweb2\n")
	c := r.client(t)
	stageStack(t, c, "shop")
	if err := c.ComposeDown(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.volumes(t), " "); strings.Contains(got, anonA) || !strings.Contains(got, "keepme") || !strings.Contains(got, labeled) {
		t.Fatalf("volumes left: %s", got)
	}
}

// A failed teardown leaves the containers, so a retry notes the volumes again;
// deleting them now would pull them from under running services.
func TestFailedStackRemovalLeavesVolumes(t *testing.T) {
	r := newVolumeRuntime(t, mounts, anonA)
	r.set(t, "ps", "web1\n")
	r.set(t, "downexit", "1")
	c := r.client(t)
	stageStack(t, c, "shop")
	if err := c.ComposeDown(context.Background(), "shop"); err == nil {
		t.Fatal("expected the failed down to be reported")
	}
	if got := r.volumes(t); len(got) != 1 {
		t.Fatalf("volumes removed although the teardown failed: %v", got)
	}
}

// KeepVolumes leaves the volumes alone and does not even look for them.
func TestKeepVolumesLeavesThemInPlace(t *testing.T) {
	r := newVolumeRuntime(t, mounts, anonA, "keepme")
	if err := r.client(t).RemoveContainerByWorkloadID(context.Background(), "wl", "web", KeepVolumes()); err != nil {
		t.Fatal(err)
	}
	// The fake lists no containers for the workload; use the direct form too.
	if err := r.client(t).removeContainerAndVolumes(context.Background(), "web", KeepVolumes()); err != nil {
		t.Fatal(err)
	}
	if got := r.volumes(t); len(got) != 2 {
		t.Fatalf("volumes after a removal that keeps them: %v", got)
	}
	if log := r.log(t); strings.Contains(log, "volume rm") || strings.Contains(log, "inspect --type=container") {
		t.Fatalf("looked at or removed volumes:\n%s", log)
	}
	if !strings.Contains(r.log(t), " rm -- web") {
		t.Fatalf("the container itself was not removed:\n%s", r.log(t))
	}

	r = newVolumeRuntime(t, mounts, anonA, "keepme")
	r.set(t, "ps", "web1\n")
	c := r.client(t)
	stageStack(t, c, "shop")
	if err := c.ComposeDown(context.Background(), "shop", KeepVolumes()); err != nil {
		t.Fatal(err)
	}
	if got := r.volumes(t); len(got) != 2 {
		t.Fatalf("stack volumes after a removal that keeps them: %v", got)
	}
	if !strings.Contains(r.log(t), " down ") {
		t.Fatalf("the stack was not taken down:\n%s", r.log(t))
	}
}
