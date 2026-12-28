package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExecReturnsOutputAndExitCode(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nerdctl")
	script := "#!/bin/sh\necho \"$*\"\ncat\necho oops >&2\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: bin, namespace: "ns"}
	res, err := c.Exec(context.Background(), "web", []string{"manage", "--admin"}, []byte("secret\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "--namespace ns exec -i web manage --admin\nsecret\n"; string(res.Stdout) != want || string(res.Stderr) != "oops\n" || res.ExitCode != 3 {
		t.Fatalf("%q %q %d", res.Stdout, res.Stderr, res.ExitCode)
	}
}

func TestExecReadsExitCodeFromNerdctlLog(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nerdctl")
	script := "#!/bin/sh\necho err >&2\necho 'time=\"2026-01-01T00:00:00Z\" level=fatal msg=\"exec failed with exit code 5\"' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := (&Client{binary: bin, namespace: "ns"}).Exec(context.Background(), "web", []string{"false"}, nil)
	if err != nil || res.ExitCode != 5 || string(res.Stderr) != "err\n" {
		t.Fatalf("%d %q %v", res.ExitCode, res.Stderr, err)
	}
}
