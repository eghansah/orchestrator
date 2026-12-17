package scripts_test

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// installerFunctions returns the named functions of install.sh, as a script.
func installerFunctions(t *testing.T, names ...string) string {
	t.Helper()
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	out := "set -euo pipefail\n"
	for _, name := range names {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}$`).Find(script)
		if f == nil {
			t.Fatalf("install.sh has no function %s", name)
		}
		out += string(f) + "\n"
	}
	return out
}

// LDAP values are written into a service file, and read back on a re-run.
func TestInstallerLDAPValues(t *testing.T) {
	dir := t.TempDir()
	script := installerFunctions(t, "load_ldap", "save_ldap", "unit_quote", "ldap_flags") + `
LDAP_KEYS="LDAP_ADDR LDAP_TLS LDAP_INSECURE LDAP_BIND_DN_TEMPLATE LDAP_BASE_DN LDAP_USER_FILTER LDAP_GROUP_DN"
DATA_DIR="$1" NO_LDAP=false LDAP_TLS=true LDAP_INSECURE=false
LDAP_ADDR=ldap.corp.example:636
LDAP_BIND_DN_TEMPLATE='%s@corp.example'
LDAP_BASE_DN='DC=corp,DC=example'
LDAP_USER_FILTER='(&(sAMAccountName=%s)(!(x=$y)))'
LDAP_GROUP_DN='CN=Ops "A" \ team,DC=corp,DC=example'
save_ldap
saved="$(ldap_flags)"
LDAP_ADDR="" LDAP_TLS=false LDAP_BIND_DN_TEMPLATE="" LDAP_BASE_DN="" LDAP_USER_FILTER="" LDAP_GROUP_DN=""
load_ldap
[ "$(ldap_flags)" = "$saved" ]
printf '%s' "$saved"
`
	out, err := exec.Command("bash", "-c", script, "bash", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		`--ldap-tls`,
		`--ldap-bind-dn-template "%%s@corp.example"`,
		`--ldap-user-filter "(&(sAMAccountName=%%s)(!(x=$$y)))"`,
		`--ldap-group-dn "CN=Ops \"A\" \\ team,DC=corp,DC=example"`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}
