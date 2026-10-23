package nerdctl

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMissingContainerClassificationRejectsRuntimeErrors(t *testing.T) {
	for _, message := range []string{"containerd socket permission denied", "containerd connection refused", "failed to inspect container \"foo\": snapshot not found", "no such containerd socket"} {
		if IsContainerNotFound(errors.New(message)) {
			t.Errorf("classified runtime failure as missing: %s", message)
		}
	}
	for _, message := range []string{"no such container: ingressd", "no such container", "no such object: ingressd",
		`inspect meshrouterd: exit status 1: time="2026-10-23T20:05:35Z" level=fatal msg="1 errors: [no such object meshrouterd]"`} {
		if !IsContainerNotFound(errors.New(message)) {
			t.Errorf("did not recognize missing container: %s", message)
		}
	}
}

func nameStoreFixture(t *testing.T) (*Client, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "store")
	socket := filepath.Join(dir, "containerd.sock")
	if err := os.WriteFile(socket, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "socket-alias")
	if err := os.Symlink(socket, alias); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "nerdctl.toml")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("data_root = %q\n", root)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NERDCTL_TOML", config)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(socket)))[:8]
	record := filepath.Join(root, hash, "names", "orchestrator", "ingressd")
	if err := os.MkdirAll(filepath.Dir(record), 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	if err := os.WriteFile(record, []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "nerdctl")
	script := `#!/bin/sh
if [ "$NAME_TEST_MODE" = "live" ]; then echo running; exit 0; fi
if [ "$NAME_TEST_MODE" = "broken" ]; then echo 'containerd connection refused' >&2; exit 1; fi
echo 'no such container' >&2
exit 1
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NAME_TEST_MODE", "")
	return &Client{binary: binary, namespace: "orchestrator", address: "unix://" + alias}, record, root, id
}

func TestOrphanNameRecoveryUsesCanonicalActiveStoreAndKeepsBackup(t *testing.T) {
	c, record, root, id := nameStoreFixture(t)
	other := filepath.Join(root, "otherhash", "names", "orchestrator", "ingressd")
	if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	// This is the escaped form emitted in nerdctl's fatal log output.
	output := fmt.Sprintf(`time="now" level=fatal msg="name-store error\nname \"ingressd\" is already used by ID \"%s\""`, id)
	repaired, err := c.RecoverNameConflict(context.Background(), "ingressd", output)
	if err != nil || !repaired {
		t.Fatalf("repaired=%v err=%v", repaired, err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("orphan name still reserved")
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != id {
		t.Fatal("other socket's record changed")
	}
	backups, err := filepath.Glob(filepath.Join(root, "*", "orphaned-names", "orchestrator", "ingressd-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups=%v err=%v", backups, err)
	}
	if got, err := os.ReadFile(backups[0]); err != nil || string(got) != id {
		t.Fatal("backup does not preserve original record")
	}
}

func TestNameRecoveryRefusesLiveOwnerAndRuntimeFailures(t *testing.T) {
	for _, mode := range []string{"live", "broken"} {
		t.Run(mode, func(t *testing.T) {
			c, record, _, id := nameStoreFixture(t)
			t.Setenv("NAME_TEST_MODE", mode)
			repaired, err := c.RecoverStaleName(context.Background(), "ingressd")
			if err == nil || repaired {
				t.Fatalf("repaired=%v err=%v", repaired, err)
			}
			if got, err := os.ReadFile(record); err != nil || string(got) != id {
				t.Fatal("reservation changed without proving orphan")
			}
		})
	}
}

func TestNameRecoveryRefusesChangedOwnerAndSymlink(t *testing.T) {
	c, record, _, id := nameStoreFixture(t)
	output := fmt.Sprintf(`name "ingressd" is already used by ID "%s"`, strings.Repeat("b", 64))
	if repaired, err := c.RecoverNameConflict(context.Background(), "ingressd", output); err != nil || repaired {
		t.Fatalf("changed owner repaired: %v %v", repaired, err)
	}
	actual := record + ".actual"
	if err := os.Rename(record, actual); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, record); err != nil {
		t.Fatal(err)
	}
	if repaired, err := c.RecoverStaleName(context.Background(), "ingressd"); err == nil || repaired {
		t.Fatalf("symlink repaired: %v %v", repaired, err)
	}
	if got, err := os.ReadFile(actual); err != nil || string(got) != id {
		t.Fatal("symlink target modified")
	}
}
