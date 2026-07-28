package nerdctl

import (
	"strings"
	"testing"
)

func TestBuildRunEphemeralArgs(t *testing.T) {
	args := buildRunEphemeralArgs("127.0.0.1:5000/nettest:v1", []string{"bridge", "mesh0"}, []string{"--target", "1.2.3.4:80"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run --rm",
		"--network bridge --network mesh0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q in: %s", want, joined)
		}
	}
	if args[len(args)-3] != "127.0.0.1:5000/nettest:v1" {
		t.Errorf("image should precede its args: %v", args)
	}
	if got := args[len(args)-2:]; strings.Join(got, " ") != "--target 1.2.3.4:80" {
		t.Errorf("probe args should trail the image: %v", args)
	}

	// No networks: no --network flags, image still present.
	noNet := buildRunEphemeralArgs("nettest:v1", nil, nil)
	if strings.Contains(strings.Join(noNet, " "), "--network") {
		t.Errorf("did not expect --network with no networks: %v", noNet)
	}
	if noNet[len(noNet)-1] != "nettest:v1" {
		t.Errorf("image should be present: %v", noNet)
	}
}
