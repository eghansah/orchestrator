package types

import (
	"fmt"
	"regexp"
	"strings"
)

var storedNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// ValidateStoredName checks the name of a new secret or config value. The name
// becomes part of an OpenBao path and of a file name on nodes, so it must be a
// single plain path segment.
func ValidateStoredName(name string) error {
	if !storedNameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: use 1-128 letters, digits, '.', '_' or '-', not starting with '.' or '-'", name)
	}
	return nil
}

// ValidateSecretPath checks an OpenBao path supplied by an import bundle. It
// must stay under SecretPathPrefix. Names created before validation existed are
// accepted as long as the path cannot escape or alter the request URL.
func ValidateSecretPath(path string) error {
	rest, ok := strings.CutPrefix(path, SecretPathPrefix)
	if !ok || strings.ContainsAny(rest, "?#%\\") {
		return fmt.Errorf("invalid secret path %q: must be a plain path under %q", path, SecretPathPrefix)
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid secret path %q: empty or dot segment", path)
		}
	}
	return nil
}
