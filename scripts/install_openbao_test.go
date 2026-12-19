package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// openbaoHarness returns a bash program holding install-openbao.sh's real
// check_token and ask_root_token, a fake bao that accepts only the token
// "right", and the given terminal settings.
func openbaoHarness(t *testing.T, dir, prompt, ttyIn, ttyOut, body string) string {
	t.Helper()
	script, err := os.ReadFile("install-openbao.sh")
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "bao")
	if err := os.WriteFile(fake, []byte(`#!/usr/bin/env bash
[ "$1 $2" = "token lookup" ] || exit 1
[ "${BAO_TOKEN:-}" = right ] && { echo "id right"; exit 0; }
echo "Error looking up token: ... permission denied" >&2
exit 2
`), 0o755); err != nil {
		t.Fatal(err)
	}
	prog := "set -euo pipefail\n" +
		"log() { echo \"$*\"; }\nfail() { echo \"FAIL: $*\"; exit 1; }\n" +
		"BAO=" + fake + "\nPROMPT=" + prompt + "\nTTY_IN=" + ttyIn + "\nTTY_OUT=" + ttyOut + "\nROOT_TOKEN=\n"
	for _, name := range []string{"listed", "check_token", "ask_root_token"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install-openbao.sh has no function %s", name)
		}
		prog += string(f) + "\n"
	}
	return prog + body
}

func runOpenbao(t *testing.T, prog string) (string, error) {
	t.Helper()
	out, err := exec.Command("bash", "-c", prog).CombinedOutput()
	return string(out), err
}

// With a terminal and no BAO_TOKEN the installer asks for the root token, takes
// a wrong one back, and never echoes what was typed.
func TestInstallerAsksForRootToken(t *testing.T) {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	for typed, want := range map[string]string{
		"right\n":        "right",
		"wrong\nright\n": "right",
		"\n\nright\n":    "right", // empty answers use up an attempt
		"a\nb\nright\n":  "right", // right on the last attempt
	} {
		os.WriteFile(in, []byte(typed), 0o600)
		os.WriteFile(out, nil, 0o600)
		got, err := runOpenbao(t, openbaoHarness(t, dir, "true", in, out, "ask_root_token\necho \"token=$ROOT_TOKEN\"\n"))
		if err != nil || !strings.HasSuffix(got, "token="+want+"\n") {
			t.Errorf("typing %q: %v\n%s", typed, err, got)
		}
		shown, _ := os.ReadFile(out)
		if strings.Contains(string(shown), "right") || strings.Contains(string(shown), "wrong") {
			t.Errorf("typing %q: the prompt echoed the token:\n%s", typed, shown)
		}
	}
}

func TestInstallerGivesUpOnWrongRootToken(t *testing.T) {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	os.WriteFile(in, []byte("a\nb\nc\nright\n"), 0o600) // the fourth try is never read
	got, err := runOpenbao(t, openbaoHarness(t, dir, "true", in, out, "ask_root_token\n"))
	if err == nil || !strings.Contains(got, "FAIL: no valid root token entered") {
		t.Errorf("want failure after three wrong tokens: %v\n%s", err, got)
	}
}

// Without a terminal, or with --no-prompt, it fails as it always did, saying
// how to give the token.
func TestInstallerDoesNotAskWithoutATerminal(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	os.WriteFile(in, []byte("right\n"), 0o600)
	for name, args := range map[string][3]string{
		"no terminal": {"true", in, filepath.Join(dir, "missing", "tty")},
		"no-prompt":   {"false", in, filepath.Join(dir, "out")},
	} {
		got, err := runOpenbao(t, openbaoHarness(t, dir, args[0], args[1], args[2], "ask_root_token\n"))
		if err == nil || !strings.Contains(got, "re-run with BAO_TOKEN=<root token>") {
			t.Errorf("%s: want the BAO_TOKEN message: %v\n%s", name, err, got)
		}
	}
}

func TestInstallerChecksTheGivenToken(t *testing.T) {
	dir := t.TempDir()
	for token, ok := range map[string]bool{"right": true, "wrong": false} {
		_, err := runOpenbao(t, openbaoHarness(t, dir, "true", "/dev/null", "/dev/null", "check_token "+token+"\n"))
		if (err == nil) != ok {
			t.Errorf("check_token %s: accepted=%v, want %v", token, err == nil, ok)
		}
	}
}

// `cmd | grep -q` under pipefail fails whenever cmd is still writing after the
// match, so the installer tried to enable a secrets engine that already existed.
// This fake bao keeps writing after the first line.
func TestInstallerListedSurvivesAChattyCommand(t *testing.T) {
	dir := t.TempDir()
	chatty := filepath.Join(dir, "chatty")
	os.WriteFile(chatty, []byte("#!/usr/bin/env bash\necho 'secret/ kv'\nsleep 0.3\nyes 'more output' | head -2000\n"), 0o755)
	body := "for i in 1 2 3; do listed '^secret/' " + chatty + "; done\n" +
		"listed '^nothing/' " + chatty + " && exit 1\necho ok\n"
	got, err := runOpenbao(t, openbaoHarness(t, dir, "true", "/dev/null", "/dev/null", body))
	if err != nil || !strings.HasSuffix(got, "ok\n") {
		t.Errorf("listed: %v\n%s", err, got)
	}
}

// staleHarness runs check_openbao_in_step from install-openbao.sh with a
// systemctl that reports OpenBao as running (or not).
func staleHarness(t *testing.T, running bool, body string) (string, error) {
	t.Helper()
	script, err := os.ReadFile("install-openbao.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	code := "3"
	if running {
		code = "0"
	}
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nexit "+code+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prog := "set -euo pipefail\nPATH=" + dir + ":$PATH\n" +
		"fail() { echo \"FAIL: $*\"; exit 1; }\nBAO_DIR=/x/openbao\nTLS_DIR=/x/openbao/tls\n"
	for _, name := range []string{"openbao_running", "check_openbao_in_step"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			// openbao_running is a one-line function.
			f = regexp.MustCompile(`(?m)^` + name + `\(\) \{.*\}$`).Find(script)
		}
		if f == nil {
			t.Fatalf("install-openbao.sh has no function %s", name)
		}
		prog += string(f) + "\n"
	}
	return runOpenbao(t, prog+body)
}

// A running OpenBao whose data directory was deleted under it must stop the
// install with a plain message, not fail later with "bad certificate".
func TestInstallerRefusesAStaleOpenbao(t *testing.T) {
	out, err := staleHarness(t, true, "check_openbao_in_step false true\n")
	if err == nil || !strings.Contains(out, "data directory /x/openbao/data does not exist") || !strings.Contains(out, "systemctl --user stop openbao") {
		t.Errorf("data removed while running: err=%v out=%s", err, out)
	}
	out, err = staleHarness(t, true, "check_openbao_in_step true false\n")
	if err == nil || !strings.Contains(out, "TLS files in /x/openbao/tls are missing") || !strings.Contains(out, "trusted CA") {
		t.Errorf("tls removed while running: err=%v out=%s", err, out)
	}
}

func TestInstallerAllowsAHealthyOrStoppedOpenbao(t *testing.T) {
	// Running and everything in place: a normal re-run.
	if out, err := staleHarness(t, true, "check_openbao_in_step true true\necho fine\n"); err != nil || !strings.Contains(out, "fine") {
		t.Errorf("healthy re-run refused: %v %s", err, out)
	}
	// Not running: a first install, or after the service was stopped.
	if out, err := staleHarness(t, false, "check_openbao_in_step false false\necho fine\n"); err != nil || !strings.Contains(out, "fine") {
		t.Errorf("stopped OpenBao refused: %v %s", err, out)
	}
}

// The check must run before anything is created, or it would see the folders
// the installer has just made.
func TestInstallerChecksBeforeCreatingFolders(t *testing.T) {
	script, err := os.ReadFile("install-openbao.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(script)
	check := strings.Index(s, `check_openbao_in_step "$DATA_EXISTED" "$TLS_EXISTED"`)
	mkdir := strings.Index(s, `mkdir -p "$BAO_DIR/data"`)
	if check < 0 || mkdir < 0 || check > mkdir {
		t.Errorf("check at %d, mkdir at %d: the check must come first", check, mkdir)
	}
}
