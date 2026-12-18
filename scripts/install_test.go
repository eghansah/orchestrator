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

// The web console question: which interface it listens on, keeping its port.
// The default is the installed address, else the data address, else the only
// address the machine has, else loopback.
func TestInstallerWebAddrPrompt(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := "set -euo pipefail\nwarn() { echo \"$*\" >&2; }\n"
	for _, name := range []string{"ask", "addresses", "choose_address", "previous", "prompt_web_addr", "web_addr_is_local"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		functions += string(f) + "\n"
	}
	functions += `ip() {
	echo '2: eth0    inet 192.168.1.20/24 scope global eth0'
	[ "$ADDRS" = one ] || echo '4: tailscale0    inet 100.94.68.104/32 scope global tailscale0'
}
UNIT_FILE="$UNIT"
WEB_ADDR="$START"
WEB_ADDR_GIVEN="$GIVEN"
prompt_web_addr
echo "addr=$WEB_ADDR"
if web_addr_is_local; then echo local; else echo remote; fi
`
	installed := t.TempDir() + "/orchestrator.service"
	if err := os.WriteFile(installed, []byte("ExecStart=/usr/local/bin/orchestrator --web-addr 100.94.68.104:9000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, start, given, data, addrs, unit, input, want, scope string }{
		{"two addresses, no data addr: this server only", "127.0.0.1:7948", "false", "", "two", "", "\n", "127.0.0.1:7948", "local"},
		{"data addr is the default", "127.0.0.1:7948", "false", "100.94.68.104", "two", "", "\n", "100.94.68.104:7948", "remote"},
		{"the machine's only address is the default", "127.0.0.1:7948", "false", "", "one", "", "\n", "192.168.1.20:7948", "remote"},
		{"every interface", "127.0.0.1:7948", "false", "100.94.68.104", "two", "", "2\n", "0.0.0.0:7948", "remote"},
		{"this server only", "127.0.0.1:7948", "false", "100.94.68.104", "two", "", "1\n", "127.0.0.1:7948", "local"},
		{"a typed address", "127.0.0.1:7948", "false", "", "two", "", "10.1.2.3\n", "10.1.2.3:7948", "remote"},
		{"a re-run keeps the installed address and port", "100.94.68.104:9000", "false", "192.168.1.20", "two", installed, "\n", "100.94.68.104:9000", "remote"},
		{"--web-addr given: no question", "0.0.0.0:7948", "true", "100.94.68.104", "two", "", "", "0.0.0.0:7948", "remote"},
	} {
		unit := c.unit
		if unit == "" {
			unit = "/nonexistent"
		}
		cmd := exec.Command("bash", "-c", functions)
		cmd.Env = append(os.Environ(), "START="+c.start, "GIVEN="+c.given, "DATA_ADDR="+c.data, "ADDRS="+c.addrs, "UNIT="+unit)
		cmd.Stdin = strings.NewReader(c.input)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.HasSuffix(string(out), "addr="+c.want+"\n"+c.scope+"\n") {
			t.Errorf("%s: answering %q: %v\n%s", c.name, c.input, err, out)
		}
		if c.given == "true" && strings.Contains(string(out), "web console listens") {
			t.Errorf("%s: the question was asked:\n%s", c.name, out)
		}
	}
}
