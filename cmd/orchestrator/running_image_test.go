package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRunningImageDigestReadsPinnedReference(t *testing.T) {
	// Like real nerdctl: a container inspect works, an image inspect of a
	// digest reference does not.
	bin := filepath.Join(t.TempDir(), "nerdctl")
	script := "#!/bin/sh\ncase \"$*\" in *--type=container*) echo '127.0.0.1:5000/ingressd@sha256:abc' ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := runningImageDigest(context.Background(), bin, "orchestrator", "", "ingressd"); got != "sha256:abc" {
		t.Fatalf("digest = %q, want sha256:abc", got)
	}
}
