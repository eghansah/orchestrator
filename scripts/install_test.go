package scripts_test

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The installer's address menu, run with its real prompt functions.
func TestInstallerAddressMenu(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := "set -euo pipefail\nwarn() { echo \"$*\" >&2; }\n"
	for _, name := range []string{"ask", "addresses", "choose_address"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		functions += string(f) + "\n"
	}
	functions += `ip() {
	echo '2: eth0    inet 192.168.1.20/24 scope global eth0'
	echo '3: docker0    inet 172.17.0.1/16 scope global docker0'
	echo '4: tailscale0    inet 100.101.102.103/32 scope global tailscale0'
}
choose_address CHOSEN "This node's IP" ""
echo "chosen=$CHOSEN"
`
	for input, want := range map[string]string{
		"\n":         "192.168.1.20",
		"2\n":        "100.101.102.103",
		"10.9.9.9\n": "10.9.9.9",
		"7\n2\n":     "100.101.102.103", // out of range, asked again
	} {
		cmd := exec.Command("bash", "-c", functions)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.HasSuffix(string(out), "chosen="+want+"\n") {
			t.Errorf("answering %q: %v\n%s", input, err, out)
		}
	}
}
