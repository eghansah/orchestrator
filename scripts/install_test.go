package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/eghansah/orchestrator/internal/meshcidr"
)

// The installer's address menu, run with its real prompt functions.
func TestInstallerAddressMenu(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := "set -euo pipefail\nwarn() { echo \"$*\" >&2; }\n"
	for _, name := range []string{"ask", "addresses", "valid_host", "typed_host_ok", "choose_address"} {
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
		// Not addresses: asked again.
		"1,2\n2\n":         "100.101.102.103", // only one here
		"3;4\n2\n":         "100.101.102.103",
		"3,4\n2\n":         "100.101.102.103",
		"10.1.1.300\n2\n":  "100.101.102.103",
		"10.1.1.1:80\n2\n": "100.101.102.103",
		"no-such-host.invalid\n2\n": "100.101.102.103",
		"localhost\n": "localhost",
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
	for _, name := range []string{"ask", "addresses", "valid_host", "typed_host_ok", "choose_address", "previous", "hosts_of", "with_port", "port_of", "prompt_web_addr", "web_addr_is_local"} {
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
	multi := t.TempDir() + "/orchestrator.service"
	if err := os.WriteFile(multi, []byte("ExecStart=/usr/local/bin/orchestrator --web-addr 127.0.0.1:7948,100.94.68.104:7948\n"), 0o600); err != nil {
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
		{"several, by number", "127.0.0.1:7948", "false", "", "two", "", "1, 4\n", "127.0.0.1:7948,100.94.68.104:7948", "remote"},
		{"several, number and typed, repeated", "127.0.0.1:7948", "false", "", "two", "", "1,10.1.2.3,1\n", "127.0.0.1:7948,10.1.2.3:7948", "remote"},
		{"every interface absorbs the rest", "127.0.0.1:7948", "false", "", "two", "", "1,2\n", "0.0.0.0:7948", "remote"},
		{"out of range is asked again", "127.0.0.1:7948", "false", "", "two", "", "1,9\n1\n", "127.0.0.1:7948", "local"},
		{"a re-run keeps several", "127.0.0.1:7948,100.94.68.104:7948", "false", "", "two", multi, "\n", "127.0.0.1:7948,100.94.68.104:7948", "remote"},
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

// A running service keeps the code it started with, so the installer must
// restart the services whose binary or unit changed, and only those, and only
// when they were already running.
func TestInstallerRestartsChangedServices(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := "set -euo pipefail\nlog() { echo \"log: $*\"; }\nwarn() { echo \"warn: $*\"; }\nrun() { \"$@\"; }\n"
	for _, name := range []string{"services_to_restart", "active_services", "restart_changed_services"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		functions += string(f) + "\n"
	}
	// systemctl reports the services named in RUNNING as active and prints any
	// other call, so the test sees exactly what the installer would run.
	functions += `systemctl() {
	if [ "$2" = is-active ]; then
		case " $RUNNING " in *" ${4%.service} "*) return 0 ;; esac
		return 1
	fi
	echo "systemctl $*"
}
NO_RESTART="$NORESTART"
active="$(active_services)"
echo "active=[$active]"
restart_changed_services "$active" "$ORCH" "$PROXYD"
`
	for _, c := range []struct {
		name, running, orch, proxyd, noRestart string
		want, notWant                          []string
	}{
		{"new orchestrator restarts both", "orchestrator proxyd", "true", "false", "false",
			[]string{"systemctl --user restart orchestrator.service proxyd.service"}, nil},
		{"only proxyd changed", "orchestrator proxyd", "false", "true", "false",
			[]string{"systemctl --user restart proxyd.service"}, []string{"orchestrator.service"}},
		{"nothing changed: nothing restarted", "orchestrator proxyd", "false", "false", "false",
			nil, []string{"systemctl", "restarting"}},
		{"a stopped service is left to enable --now", "", "true", "true", "false",
			nil, []string{"systemctl", "restarting"}},
		{"orchestrator changed but only proxyd was running", "proxyd", "true", "false", "false",
			[]string{"systemctl --user restart proxyd.service"}, []string{"orchestrator.service"}},
		{"--no-restart says what to run and restarts nothing", "orchestrator proxyd", "true", "true", "true",
			[]string{"warn: orchestrator.service proxyd.service keep running the old version until restarted: systemctl --user restart orchestrator.service proxyd.service"},
			[]string{"\nsystemctl --user restart"}},
	} {
		cmd := exec.Command("bash", "-c", functions)
		cmd.Env = append(os.Environ(), "RUNNING="+c.running, "ORCH="+c.orch, "PROXYD="+c.proxyd, "NORESTART="+c.noRestart)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s: %v\n%s", c.name, err, out)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(string(out), w) {
				t.Errorf("%s: missing %q in\n%s", c.name, w, out)
			}
		}
		// Look past the "active=[...]" line, which names the services.
		_, after, _ := strings.Cut(string(out), "\n")
		for _, nw := range c.notWant {
			if strings.Contains("\n"+after, nw) {
				t.Errorf("%s: unexpected %q in\n%s", c.name, nw, out)
			}
		}
	}
}

// The mesh range question: only a new cluster chooses one, and it must clear
// the host's networks before the installer accepts it.
func TestInstallerMeshRange(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^MESH_CIDR_DEFAULT="([^"]+)"`).FindSubmatch(script)
	if m == nil || string(m[1]) != meshcidr.Default {
		t.Fatalf("install.sh's default range %q does not match meshcidr.Default %q", m, meshcidr.Default)
	}

	functions := "set -uo pipefail\nwarn() { echo \"warn: $*\"; }\nfail() { echo \"fail: $*\"; exit 3; }\n" +
		"MESH_CIDR_DEFAULT=" + meshcidr.Default + "\n"
	for _, name := range []string{"ask", "resolve_mesh_cidr"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		functions += string(f) + "\n"
	}
	functions += `interactive() { [ "$TTY" = yes ]; }
previous() { echo "$PREV"; }
mesh_cidr_check() {
	echo "check $1" >>"$CHECKLOG"
	case " $CLASH " in *" $1 "*) echo "the mesh range $1 overlaps networks this host uses"; return 1 ;; esac
	echo "$1 overlaps no network this host uses"
}
MESH="$MESH"; BOOTSTRAP="$BOOTSTRAP"; MESH_CIDR="$GIVEN"
UNIT_FILE="$UNIT"
resolve_mesh_cidr
cat "$CHECKLOG"
echo "cidr=[$MESH_CIDR]"
`
	installed := t.TempDir() + "/orchestrator.service"
	if err := os.WriteFile(installed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, mesh, bootstrap, given, prev, unit, clash, tty, input string
		want, notWant                                               []string
	}{
		{name: "mesh off: nothing to decide", mesh: "false", bootstrap: "true", unit: "/none", tty: "yes",
			want: []string{"cidr=[]"}, notWant: []string{"check "}},
		{name: "new cluster, Enter takes the default", mesh: "true", bootstrap: "true", unit: "/none", tty: "yes", input: "\n",
			want: []string{"cidr=[172.29.0.0/16]", "check 172.29.0.0/16"}},
		{name: "new cluster, a typed range", mesh: "true", bootstrap: "true", unit: "/none", tty: "yes", input: "172.28.0.0/16\n",
			want: []string{"cidr=[172.28.0.0/16]"}},
		{name: "a clashing answer is asked again", mesh: "true", bootstrap: "true", unit: "/none", tty: "yes", clash: "172.29.0.0/16", input: "\n172.28.0.0/16\n",
			want: []string{"warn: the mesh range 172.29.0.0/16 overlaps", "cidr=[172.28.0.0/16]"}},
		{name: "no terminal: a clash fails the install", mesh: "true", bootstrap: "true", unit: "/none", tty: "no", clash: "172.29.0.0/16",
			want: []string{"fail: choose a mesh range", "overlaps networks this host uses"}, notWant: []string{"cidr="}},
		{name: "no terminal: the default is used when clear", mesh: "true", bootstrap: "true", unit: "/none", tty: "no",
			want: []string{"cidr=[172.29.0.0/16]"}},
		{name: "an explicit range is checked too", mesh: "true", bootstrap: "true", given: "100.64.0.0/10", unit: "/none", tty: "no", clash: "100.64.0.0/10",
			want: []string{"fail: choose a mesh range"}, notWant: []string{"cidr="}},
		{name: "an explicit range is used without asking", mesh: "true", bootstrap: "true", given: "172.28.0.0/16", unit: "/none", tty: "yes",
			want: []string{"cidr=[172.28.0.0/16]"}},
		{name: "a re-run keeps the installed range and does not recheck it", mesh: "true", bootstrap: "true", prev: "172.28.0.0/16", unit: installed, tty: "yes", clash: "172.28.0.0/16",
			want: []string{"cidr=[172.28.0.0/16]"}, notWant: []string{"check ", "fail"}},
		{name: "an installed node without a range keeps none", mesh: "true", bootstrap: "true", unit: installed, tty: "yes",
			want: []string{"cidr=[]"}, notWant: []string{"check "}},
		{name: "a joining node leaves the range to the cluster", mesh: "true", bootstrap: "false", unit: "/none", tty: "yes",
			want: []string{"cidr=[]"}, notWant: []string{"check "}},
	} {
		cmd := exec.Command("bash", "-c", functions)
		cmd.Env = append(os.Environ(), "MESH="+c.mesh, "BOOTSTRAP="+c.bootstrap, "GIVEN="+c.given, "PREV="+c.prev,
			"UNIT="+c.unit, "CLASH="+c.clash, "TTY="+c.tty, "CHECKLOG="+filepath.Join(t.TempDir(), "checks"))
		cmd.Stdin = strings.NewReader(c.input)
		out, _ := cmd.CombinedOutput() // fail exits 3 on purpose
		for _, w := range c.want {
			if !strings.Contains(string(out), w) {
				t.Errorf("%s: missing %q in\n%s", c.name, w, out)
			}
		}
		for _, nw := range c.notWant {
			if strings.Contains(string(out), nw) {
				t.Errorf("%s: unexpected %q in\n%s", c.name, nw, out)
			}
		}
	}
}

// An orchestrator that is running while its data directory did not exist was
// deleted under: with an unchanged unit the installer would never restart it.
func TestInstallerRefusesAnOrchestratorRunningOnDeletedData(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	f := regexp.MustCompile(`(?ms)^check_orchestrator_in_step\(\) \{.*?^\}$`).Find(script)
	if f == nil {
		t.Fatal("install.sh has no check_orchestrator_in_step")
	}
	run := func(dry, call string) (string, error) {
		prog := "set -euo pipefail\nDATA_DIR=/x/orch\nDRY_RUN=" + dry + "\n" +
			"warn() { echo \"WARN: $*\"; }\nfail() { echo \"FAIL: $*\"; exit 1; }\n" + string(f) + "\n" + call + "\necho done\n"
		out, err := exec.Command("bash", "-c", prog).CombinedOutput()
		return string(out), err
	}
	// active, unit unchanged, data dir was missing: refuse.
	out, err := run("false", `check_orchestrator_in_step " orchestrator proxyd " false false`)
	if err == nil || !strings.Contains(out, "data directory /x/orch did not exist") || !strings.Contains(out, "systemctl --user stop proxyd orchestrator") {
		t.Errorf("stale orchestrator accepted: %v %s", err, out)
	}
	// A dry run only warns.
	if out, err := run("true", `check_orchestrator_in_step " orchestrator " false false`); err != nil || !strings.Contains(out, "WARN:") || !strings.Contains(out, "done") {
		t.Errorf("dry run: %v %s", err, out)
	}
	for name, call := range map[string]string{
		"a changed unit restarts it anyway": `check_orchestrator_in_step " orchestrator " true false`,
		"the data dir existed":              `check_orchestrator_in_step " orchestrator " false true`,
		"it is not running":                 `check_orchestrator_in_step " " false false`,
		"only proxyd is running":            `check_orchestrator_in_step " proxyd " false false`,
	} {
		if out, err := run("false", call); err != nil || !strings.Contains(out, "done") {
			t.Errorf("%s: refused: %v %s", name, err, out)
		}
	}
}

// Listen values from options, or saved by an earlier installer, are checked
// before they reach the service unit.
func TestInstallerValidListen(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions := "set -euo pipefail\n"
	for _, name := range []string{"valid_host", "valid_listen"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		functions += string(f) + "\n"
	}
	functions += `valid_listen "$1"`
	for value, want := range map[string]bool{
		"": true, "127.0.0.1:7948": true, ":7948": true, "[::1]:7948": true,
		"box.example:7948": true, "127.0.0.1:7948,10.0.0.1:7948": true,
		"3,4:7948": false, "3;4:7948": false, "10.0.0.1": false,
		"10.0.0.300:7948": false, "10.0.0.1:99999": false, "10.0.0.1:80:7948": false,
	} {
		err := exec.Command("bash", "-c", functions, "bash", value).Run()
		if (err == nil) != want {
			t.Errorf("%q: valid=%v, want %v", value, err == nil, want)
		}
	}
}

// An upgrade must say so when the host proxy does not send what ingressd needs.
func TestInstallerWarnsAboutProxyProtocol(t *testing.T) {
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	f := regexp.MustCompile(`(?ms)^check_proxy_protocol\(\) \{.*?^\}$`).Find(script)
	if f == nil {
		t.Fatal("install.sh has no check_proxy_protocol")
	}
	run := func(upgrade, config string) string {
		cfg := filepath.Join(t.TempDir(), "haproxy.cfg")
		if config != "" {
			if err := os.WriteFile(cfg, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		prog := "set -euo pipefail\nUPGRADE=" + upgrade + "\nwarn() { echo \"WARN: $*\"; }\n" + string(f) +
			"\ncheck_proxy_protocol \"$1\" 127.0.0.1:8080,127.0.0.1:8443\n"
		out, err := exec.Command("bash", "-c", prog, "bash", cfg).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	if out := run("false", "  server a 127.0.0.1:8443 ssl verify none\n"); !strings.Contains(out, "server a 127.0.0.1:8443") {
		t.Errorf("missing send-proxy not reported: %q", out)
	}
	for name, config := range map[string]string{
		"sends it":       "  server a 127.0.0.1:8443 ssl send-proxy-v2\n",
		"default-server": "  default-server send-proxy\n  server a 127.0.0.1:8443\n",
		"another port":   "  server a 127.0.0.1:9000\n",
	} {
		if out := run("true", config); out != "" {
			t.Errorf("%s: %q", name, out)
		}
	}
	if out := run("true", ""); !strings.Contains(out, "WARN:") {
		t.Errorf("unreadable config on upgrade: %q", out)
	}
	if out := run("false", ""); out != "" {
		t.Errorf("fresh install without HAProxy: %q", out)
	}
}
