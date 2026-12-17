package types

import (
	"fmt"
	"regexp"
)

// Ingress host names and path prefixes are written into the HAProxy
// configuration as they are, so anything that could end a word or a line, start
// a comment or be expanded there is refused.
var (
	ingressHostRe = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9_]([A-Za-z0-9_.-]{0,251}[A-Za-z0-9_.])?(:[0-9]{1,5})?$`)
	ingressPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~!$&()*+,;=:@%/-]{0,1000}$`)
)

// ValidateIngressHost checks a rule or domain host name. Empty means any host.
func ValidateIngressHost(host string) error {
	if host != "" && !ingressHostRe.MatchString(host) {
		return fmt.Errorf("invalid host name %q", host)
	}
	return nil
}

// ValidateIngressPath checks a rule's path prefix. Empty means every path.
func ValidateIngressPath(prefix string) error {
	if prefix != "" && !ingressPathRe.MatchString(prefix) {
		return fmt.Errorf("invalid path prefix %q: it must start with / and contain no spaces, quotes, '#', '\\' or braces", prefix)
	}
	return nil
}
