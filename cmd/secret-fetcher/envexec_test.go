package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEnvExec(t *testing.T) {
	dir := t.TempDir()
	file := func(name, value string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(value), 0o400); err != nil {
			t.Fatal(err)
		}
		return p
	}
	value := " a=b\nc \n" // passed on byte for byte
	_, argv, env, err := envExec([]string{"DB=" + file("db", value), "--", "sh", "-c", "true", "--"},
		[]string{"DB=from-image", "KEEP=1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sh", "-c", "true", "--"}; !slices.Equal(argv, want) {
		t.Errorf("argv = %q, want %q", argv, want)
	}
	if want := []string{"KEEP=1", "DB=" + value}; !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}

	for name, args := range map[string][]string{
		"missing file": {"DB=" + filepath.Join(dir, "none"), "--", "sh"},
		"zero byte":    {"DB=" + file("nul", "s3cret\x00"), "--", "sh"},
		"no command":   {"DB=" + file("x", "v"), "--"},
		"bad argument": {"DB", "--", "sh"},
	} {
		_, _, _, err := envExec(args, nil)
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: the error shows the value: %v", name, err)
		}
	}
}

func TestInstallHelper(t *testing.T) {
	dir := t.TempDir()
	if err := installHelper(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, helperName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o555 || info.Size() == 0 {
		t.Errorf("helper: mode %v, %d bytes", info.Mode(), info.Size())
	}
}
