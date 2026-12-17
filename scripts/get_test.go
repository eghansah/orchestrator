// Package scripts_test checks the install scripts against the rest of the build.
package scripts_test

import (
	"os"
	"regexp"
	"testing"
)

// get.sh runs on its own, so it repeats the versions and checksums the Makefile
// pins. They must not drift apart.
func TestGetScriptPinsMatchTheBuild(t *testing.T) {
	read := func(path, pattern string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(`(?m)^` + pattern).FindSubmatch(data)
		if m == nil {
			t.Fatalf("%s: nothing matches %s", path, pattern)
		}
		return string(m[1])
	}
	for _, p := range []struct{ name, script, file, variable string }{
		{"nerdctl version", "NERDCTL_VERSION", "../Makefile", "NERDCTL_VERSION"},
		{"nerdctl checksum", "NERDCTL_SHA256", "../mk/nerdctl-checksums.mk", "NERDCTL_SHA256_AMD64"},
		{"OpenBao version", "OPENBAO_VERSION", "../Makefile", "OPENBAO_VERSION"},
		{"OpenBao checksum", "OPENBAO_SHA256", "../mk/openbao-checksums.mk", "OPENBAO_SHA256_AMD64"},
	} {
		want := read(p.file, p.variable+`\s*:=\s*(\S+)`)
		if got := read("get.sh", p.script+`="([^"]*)"`); got != want {
			t.Errorf("%s: get.sh has %q, the build has %q", p.name, got, want)
		}
	}
}
