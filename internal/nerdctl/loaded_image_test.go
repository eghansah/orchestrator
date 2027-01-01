package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

// An image loaded under a name with no registry is listed, but `image inspect`
// finds it only by ID.
func TestLocalImageStoredUnderShortName(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nerdctl")
	script := `#!/bin/sh
case "$*" in
  *"image inspect"*abc123*) echo '{}' ;;
  *"image inspect"*) exit 1 ;;
  *" images "*) echo '{"ID":"abc123","Name":"app:v1"}'; echo '{"ID":"def456","Name":"other:latest"}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "test"}
	for image, want := range map[string]string{"app:v1": "abc123", "other": "def456", "app:v2": "", "docker.io/library/app:v1": ""} {
		if got, ok := c.localImage(context.Background(), image); got != want || ok != (want != "") {
			t.Errorf("localImage(%q) = %q, %v; want %q", image, got, ok, want)
		}
	}
}

func TestRunArgsBlankInheritedComposeLabels(t *testing.T) {
	args := strings.Join(buildRunArgs("w1", types.ContainerSpec{Name: "app", Image: "app:v1"}, nil, "", 0, "", nil), " ")
	for _, want := range []string{"--label com.docker.compose.project= ", "--label com.docker.compose.service= "} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q do not contain %q", args, want)
		}
	}
}
