package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// uninstallHome lays out what install.sh leaves in a home directory, with
// stand-ins for systemctl, nerdctl and rootlesskit that log their arguments.
func uninstallHome(t *testing.T, otherNamespaceInUse bool) (home, data, calls string, run func(args ...string) (string, error)) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("uninstall.sh refuses to run as root")
	}
	home = t.TempDir()
	data = filepath.Join(home, ".local/share/orchestrator")
	bin := filepath.Join(data, "vendor/nerdctl-full/bin")
	units := filepath.Join(home, ".config/systemd/user")
	calls = filepath.Join(t.TempDir(), "calls")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	other := ""
	if otherNamespaceInUse {
		other = "abc"
	}
	write(filepath.Join(bin, "nerdctl"), `#!/bin/sh
echo "nerdctl $*" >>`+calls+`
case "$*" in
"namespace ls -q") echo orchestrator; echo mine ;;
"-n orchestrator ps -aq") echo c1 ;;
"-n orchestrator volume ls -q") echo v1 ;;
"-n mine ps -aq") echo "`+other+`" ;;
esac
`)
	write(filepath.Join(bin, "rootlesskit"), "#!/bin/sh\nexec \"$@\"\n")
	write(filepath.Join(home, "stub/systemctl"), "#!/bin/sh\necho \"systemctl $*\" >>"+calls+"\n")
	write(filepath.Join(units, "orchestrator.service"), "ExecStart=x \\\n  --nerdctl "+bin+"/nerdctl \\\n  --namespace orchestrator \\\n  --data-dir "+data+" \\\n")
	write(filepath.Join(units, "containerd.service"), "")
	write(filepath.Join(units, "containerd.service.d/path-override.conf"), "[Service]\nEnvironment=PATH="+bin+":/usr/bin\n")
	write(filepath.Join(data, "admin-token"), "t")
	write(filepath.Join(home, ".local/bin/ctl"), "")
	write(filepath.Join(home, ".bashrc"), "alias a=b\n# added by orchestrator install.sh\nexport XDG_RUNTIME_DIR=/run/user/1\nalias c=d\n")

	run = func(args ...string) (string, error) {
		cmd := exec.Command("bash", append([]string{"uninstall.sh"}, args...)...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + filepath.Join(home, "stub") + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	return
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestUninstall(t *testing.T) {
	for _, args := range [][]string{nil, {"--dry-run"}} {
		home, data, calls, run := uninstallHome(t, false)
		out, err := run(args...)
		// Without a terminal and --yes it refuses; a dry run only reports.
		if (args == nil) != (err != nil) {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		log, _ := os.ReadFile(calls)
		if !exists(data) || !exists(filepath.Join(home, ".local/bin/ctl")) ||
			strings.Contains(string(log), "rm -f") || strings.Contains(string(log), "disable") {
			t.Fatalf("%v changed something:\n%s\n%s", args, out, log)
		}
	}

	home, data, calls, run := uninstallHome(t, false)
	out, err := run("--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	log, _ := os.ReadFile(calls)
	for _, want := range []string{"disable --now orchestrator.service", "disable --now containerd.service",
		"-n orchestrator rm -f c1", "-n orchestrator volume rm -f v1"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("did not run %q:\n%s", want, log)
		}
	}
	if exists(data) || exists(filepath.Join(home, ".local/bin/ctl")) ||
		exists(filepath.Join(home, ".config/systemd/user/orchestrator.service")) {
		t.Fatalf("left behind:\n%s", out)
	}
	if rc, _ := os.ReadFile(filepath.Join(home, ".bashrc")); string(rc) != "alias a=b\nalias c=d\n" {
		t.Errorf(".bashrc = %q", rc)
	}
}

func TestUninstallKeepsWhatIsNotItsOwn(t *testing.T) {
	// Containers in another namespace: the runtime and its binaries stay.
	home, data, calls, run := uninstallHome(t, true)
	out, err := run("--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	log, _ := os.ReadFile(calls)
	if strings.Contains(string(log), "disable --now containerd") || strings.Contains(string(log), "-n mine rm") ||
		!exists(filepath.Join(data, "vendor/nerdctl-full/bin/nerdctl")) || exists(filepath.Join(data, "admin-token")) ||
		!exists(filepath.Join(home, ".config/systemd/user/containerd.service")) {
		t.Fatalf("shared runtime:\n%s\n%s", out, log)
	}

	_, data, calls, run = uninstallHome(t, false)
	if out, err := run("--yes", "--keep-data"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	log, _ = os.ReadFile(calls)
	if !exists(filepath.Join(data, "admin-token")) || strings.Contains(string(log), "volume rm") {
		t.Fatalf("--keep-data:\n%s", log)
	}

	// A folder that is not a data directory is never deleted.
	home, _, _, run = uninstallHome(t, false)
	docs := filepath.Join(home, "documents")
	if err := os.MkdirAll(filepath.Join(docs, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{docs, home, "relative"} {
		if out, err := run("--yes", "--data-dir", dir); err == nil && dir != "relative" {
			t.Errorf("--data-dir %s was accepted:\n%s", dir, out)
		}
	}
	if !exists(filepath.Join(docs, "work")) {
		t.Fatal("deleted a folder that was not ours")
	}
}
