package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeComposeNerdctl stands in for nerdctl: `compose ... down` exits with
// downExit, and `ps` prints psOut. Every invocation is appended to the log.
func fakeComposeNerdctl(t *testing.T, downExit, psOut string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "` + log + `"
for a in "$@"; do
  case "$a" in
    down) echo "down failed" >&2; exit ` + downExit + ` ;;
    ps) printf '` + psOut + `'; exit 0 ;;
    rm) exit 0 ;;
  esac
done
`
	bin = filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// stageStack writes the compose file and a staged secret file for stack.
func stageStack(t *testing.T, c *Client, stack string) (composeDir, secretDir string) {
	t.Helper()
	composeDir = filepath.Join(c.dataDir, "stacks", stack)
	secretDir = filepath.Join(secretsRuntimeRoot(), stack)
	for _, d := range []string{composeDir, secretDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(composeDir, "docker-compose.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "token"), []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	return composeDir, secretDir
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestComposeDownFailureKeepsFilesForRetry(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bin, _ := fakeComposeNerdctl(t, "1", "")
	c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
	composeDir, secretDir := stageStack(t, c, "shop")

	err := c.ComposeDown(context.Background(), "shop")
	if err == nil || !strings.Contains(err.Error(), "down failed") {
		t.Fatalf("err = %v, want nerdctl's stderr", err)
	}
	if !exists(composeDir) || !exists(secretDir) {
		t.Fatalf("failed down deleted retry state: compose dir %v, secret dir %v", exists(composeDir), exists(secretDir))
	}

	// The retry finds the compose file and completes.
	c.binary, _ = fakeComposeNerdctl(t, "0", "")
	if err := c.ComposeDown(context.Background(), "shop"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if exists(composeDir) || exists(secretDir) {
		t.Fatal("successful down left the compose or secret dir behind")
	}
}

func TestComposeDownWithoutComposeFile(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	// Nothing left: already torn down, so it succeeds without running down.
	bin, log := fakeComposeNerdctl(t, "1", "")
	c := &Client{binary: bin, namespace: "test", dataDir: t.TempDir()}
	if err := c.ComposeDown(context.Background(), "shop"); err != nil {
		t.Fatalf("already-gone stack: %v", err)
	}
	if got := calls(t, log); strings.Contains(got, "down") || !strings.Contains(got, "label="+ComposeProjectLabel+"=shop") {
		t.Fatalf("calls:\n%s", got)
	}

	// Leftover project containers are force-removed.
	bin, log = fakeComposeNerdctl(t, "1", `abc\ndef\n`)
	c.binary = bin
	if err := c.ComposeDown(context.Background(), "shop"); err != nil {
		t.Fatalf("leftovers: %v", err)
	}
	if got := calls(t, log); !strings.Contains(got, "rm -f abc def") {
		t.Fatalf("leftover containers not removed; calls:\n%s", got)
	}
}

func TestComposeDownWaitsForProjectNetwork(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "nerdctl")
	count := filepath.Join(dir, "network-polls")
	script := `#!/bin/sh
case " $* " in
  *" network ls "*)
    n=0
    [ ! -f "` + count + `" ] || n=$(cat "` + count + `")
    n=$((n + 1))
    echo "$n" > "` + count + `"
    if [ "$n" -le 2 ]; then
      echo '{"Name":"shop_default"}'
    fi
    echo '{"Name":"shared"}'
    echo '{"Name":"host"}'
    echo '{"Name":"none"}' ;;
  *" network inspect -- host "*|*" network inspect -- none "*)
    echo "no network found" >&2; exit 1 ;;
  *" network inspect -- shop_default "*)
    echo '[{"Name":"shop_default","Labels":{"com.docker.compose.project":"shop"}}]' ;;
  *" network inspect -- shared "*)
    echo '[{"Name":"shared","Labels":{}}]' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "test", dataDir: dir}
	composeDir, secretDir := stageStack(t, c, "shop")
	if err := c.ComposeDown(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(count); err != nil || strings.TrimSpace(string(got)) != "3" {
		t.Fatalf("network polls = %q, %v; want 3", got, err)
	}
	if exists(composeDir) || exists(secretDir) {
		t.Fatal("compose or secret files remained after network removal")
	}
}

func TestComposeDownKeepsFilesWhileNetworkRemains(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "nerdctl")
	script := `#!/bin/sh
case " $* " in
  *" network ls "*) echo '{"Name":"shop_default"}' ;;
  *" network inspect -- shop_default "*) echo '[{"Name":"shop_default","Labels":{"com.docker.compose.project":"shop"}}]' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "test", dataDir: dir}
	composeDir, secretDir := stageStack(t, c, "shop")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.ComposeDown(ctx, "shop"); err == nil {
		t.Fatal("removal succeeded while the project network remained")
	}
	if !exists(composeDir) || !exists(secretDir) {
		t.Fatal("failed removal deleted files needed for retry")
	}
}

// With no compose file there is no `compose down` to delete the networks, so
// the fallback must remove them itself.
func TestComposeDownWithoutComposeFileRemovesNetworks(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "nerdctl")
	removed := filepath.Join(dir, "removed")
	script := `#!/bin/sh
case " $* " in
  *" network ls "*) [ -f "` + removed + `" ] || echo '{"Name":"shop_default"}' ;;
  *" network inspect -- shop_default "*) echo '[{"Name":"shop_default","Labels":{"com.docker.compose.project":"shop"}}]' ;;
  *" network rm -- shop_default "*) : > "` + removed + `" ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "test", dataDir: dir}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.ComposeDown(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if !exists(removed) {
		t.Fatal("project network was not removed")
	}
}
