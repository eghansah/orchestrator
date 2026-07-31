package nerdctl

import (
	"strings"
	"testing"
)

func TestBuildCronRunArgs(t *testing.T) {
	args := buildCronRunArgs("f1", "alpine:latest", []string{"echo", "hello"}, []string{"FOO=bar"}, []string{"bridge", "mesh0"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run --rm",
		"--name cron-f1",
		"--network bridge --network mesh0",
		"--env FOO=bar",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	if args[len(args)-3] != "alpine:latest" {
		t.Errorf("image should precede its command: %v", args)
	}
	if got := args[len(args)-2:]; strings.Join(got, " ") != "echo hello" {
		t.Errorf("command should trail the image: %v", args)
	}

	// No networks/env/command: still --rm + --name + image, nothing else extra.
	minimal := buildCronRunArgs("f2", "alpine:latest", nil, nil, nil)
	if strings.Contains(strings.Join(minimal, " "), "--network") {
		t.Errorf("did not expect --network with no networks: %v", minimal)
	}
	if strings.Contains(strings.Join(minimal, " "), "--env") {
		t.Errorf("did not expect --env with no env vars: %v", minimal)
	}
	if minimal[len(minimal)-1] != "alpine:latest" {
		t.Errorf("image should be present: %v", minimal)
	}
}

func TestTailString(t *testing.T) {
	if got := tailString("short", 100); got != "short" {
		t.Errorf("expected unchanged short string, got %q", got)
	}
	long := strings.Repeat("x", 200) + "END"
	got := tailString(long, 10)
	if got != strings.Repeat("x", 7)+"END" {
		t.Errorf("expected last 10 bytes, got %q", got)
	}
	if len(got) != 10 {
		t.Errorf("expected length 10, got %d", len(got))
	}
}
