package scripts_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCtlRelease lays out a release directory the way the Makefile does, with a
// stub ctl for this machine, and returns it with the file name get-ctl.sh will ask for.
func fakeCtlRelease(t *testing.T, version, stub string) (dir, name string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("get-ctl.sh supports Linux and macOS")
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		t.Skip("no ctl build for " + arch)
	}
	dir = t.TempDir()
	name = fmt.Sprintf("ctl-%s-%s-%s", version, runtime.GOOS, arch)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSums(t, dir, name)
	return dir, name
}

func writeSums(t *testing.T, dir string, names ...string) {
	t.Helper()
	var sums strings.Builder
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), n)
	}
	if err := os.WriteFile(filepath.Join(dir, "checksums.sha256"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runGetCtl(t *testing.T, base, version, installDir string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "get-ctl.sh")
	cmd.Env = append(os.Environ(), "ORCHESTRATOR_BASE_URL=file://"+base, "ORCHESTRATOR_VERSION="+version,
		"INSTALL_DIR="+installDir, "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const stubCtl = "#!/bin/sh\necho v1.2.3\n"

func TestGetCtlInstallsAndReplaces(t *testing.T) {
	dir, _ := fakeCtlRelease(t, "v1.2.3", stubCtl)
	dest := filepath.Join(t.TempDir(), "bin") // does not exist yet
	out, err := runGetCtl(t, dir, "v1.2.3", dest)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	info, statErr := os.Stat(filepath.Join(dest, "ctl"))
	if statErr != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("ctl not installed as an executable: %v %v", statErr, info)
	}
	for _, want := range []string{"installed v1.2.3", "ctl login --server HOST:PORT"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// A second run replaces it, and leaves no temporary file behind.
	if out, err = runGetCtl(t, dir, "v1.2.3", dest); err != nil || !strings.Contains(out, "replacing the ctl") {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 1 {
		t.Errorf("install dir holds %d entries, want just ctl", len(entries))
	}
}

func TestGetCtlRefusesWhatDoesNotCheckOut(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dest, "ctl")
	if err := os.WriteFile(existing, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The download does not match its checksum.
	dir, name := fakeCtlRelease(t, "v1.2.3", stubCtl)
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGetCtl(t, dir, "v1.2.3", dest); err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Errorf("tampered download: %v\n%s", err, out)
	}

	// The release has no ctl build for this machine (releases before the client was split out).
	dir2, name2 := fakeCtlRelease(t, "v1.2.3", stubCtl)
	if err := os.WriteFile(filepath.Join(dir2, "other"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSums(t, dir2, "other")
	_ = name2
	if out, err := runGetCtl(t, dir2, "v1.2.3", dest); err == nil || !strings.Contains(out, "has no ctl build for") {
		t.Errorf("release without a ctl: %v\n%s", err, out)
	}

	// Nothing was installed over the existing ctl by either failure.
	if data, _ := os.ReadFile(existing); !strings.Contains(string(data), "old") {
		t.Errorf("a refused install replaced the existing ctl:\n%s", data)
	}
}

func TestGetCtlRejectsOddVersions(t *testing.T) {
	dir, _ := fakeCtlRelease(t, "v1.2.3", stubCtl)
	for _, v := range []string{"latest", "1.2.3", "v1.2;rm -rf x", "v1.2/../x", "v1 2"} {
		if out, err := runGetCtl(t, dir, v, t.TempDir()); err == nil || !strings.Contains(out, "[FAIL]") {
			t.Errorf("version %q accepted: %v\n%s", v, err, out)
		}
	}
}

// The script and the Makefile must agree on the file names.
func TestGetCtlNamesMatchTheMakefile(t *testing.T) {
	script, err := os.ReadFile("get-ctl.sh")
	if err != nil {
		t.Fatal(err)
	}
	makefile, err := os.ReadFile("../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `name="ctl-$version-$os-$arch"`) {
		t.Error(`get-ctl.sh no longer asks for ctl-$version-$os-$arch`)
	}
	for _, want := range []string{
		"$(DIST)/ctl-$(VERSION)-$(1)-$(2)",
		"CTL_PLATFORMS     := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64",
		"ctl-$(VERSION)-* > checksums.sha256",
	} {
		if !strings.Contains(string(makefile), want) {
			t.Errorf("Makefile lacks %q", want)
		}
	}
}
