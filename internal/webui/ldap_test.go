package webui

import "testing"

func TestLDAPTLSConfigNamesTheServer(t *testing.T) {
	for addr, want := range map[string]string{
		"ldap.corp.example:389": "ldap.corp.example",
		"ldap.corp.example":     "ldap.corp.example",
		"[fd00::1]:636":         "fd00::1",
	} {
		if got := ldapTLSConfig(LDAPConfig{Addr: addr}).ServerName; got != want {
			t.Errorf("%s: %q, want %q", addr, got, want)
		}
	}
}
