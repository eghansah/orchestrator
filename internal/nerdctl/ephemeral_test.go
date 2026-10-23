package nerdctl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildRunEphemeralArgs(t *testing.T) {
	args := buildRunEphemeralArgs("probe", "127.0.0.1:5000/nettest:v1", []string{"bridge", "mesh0"}, nil, []string{"--target", "1.2.3.4:80"})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run --rm --name probe",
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
	noNet := buildRunEphemeralArgs("", "nettest:v1", nil, nil, nil)
	if strings.Contains(strings.Join(noNet, " "), "--network") {
		t.Errorf("did not expect --network with no networks: %v", noNet)
	}
	if noNet[len(noNet)-1] != "nettest:v1" {
		t.Errorf("image should be present: %v", noNet)
	}
}

func TestRunEphemeralMeshProbeUsesWorkloadResolver(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	log := filepath.Join(dir, "log")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho \"$*\" >> "+log+"\necho '{}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary, dnsIP: "192.0.2.1", dnsPort: 5353}
	c.SetMeshNetwork("mesh0")
	c.SetMeshDNS("100.64.1.1")
	for _, nets := range [][]string{{"bridge", "mesh0"}, {"bridge"}} {
		if _, err := c.RunEphemeral(context.Background(), "nettest", nets, []string{"--target", "web.mesh:80"}, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("runs: %q", data)
	}
	if !strings.Contains(lines[0], "--dns 100.64.1.1 --dns-search svc.local --dns-search mesh nettest") || strings.Contains(lines[0], "port:") {
		t.Errorf("mesh probe lacks the workload resolver: %s", lines[0])
	}
	if strings.Contains(lines[1], "--dns") {
		t.Errorf("non-mesh probe changed: %s", lines[1])
	}
}

func TestRunEphemeralRemovesProbeOnTimeout(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nerdctl")
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\ncase \" $* \" in *\" run \"*) exec sleep 5 ;; esac\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := &Client{binary: binary}
	if _, err := c.RunEphemeral(context.Background(), "nettest", []string{"bridge"}, nil, 100*time.Millisecond); err == nil {
		t.Fatal("timed-out probe reported success")
	}
	data, _ := os.ReadFile(log)
	if !strings.Contains(string(data), "rm -f nettest-") {
		t.Fatalf("probe container not removed: %q", data)
	}
}
