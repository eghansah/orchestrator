// Package doctor holds the deployment readiness checks behind "ctl doctor".
// Each check reads state or makes one bounded request, never changes anything,
// and says whether a fault is the cluster's own or lies outside it (public DNS,
// a provider's firewall), because the fix and who makes it differ.
package doctor

import "fmt"

// Status is the outcome of one check.
type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn" // works, but something deserves a look
	Fail Status = "fail"
	Skip Status = "skip" // not applicable or could not be tested; Message says why
)

// Scope says who can fix a failed check.
type Scope string

const (
	// Cluster faults are in the cluster's own configuration or software.
	Cluster Scope = "cluster"
	// External faults are in something the orchestrator does not manage: public
	// DNS records, a provider firewall, a host HAProxy.
	External Scope = "external"
)

// Check is one result.
type Check struct {
	ID       string   `json:"id"`      // stable, e.g. "registry", "openbao", "acme"
	Subject  string   `json:"subject"` // what was checked: an image, a domain, a service
	Status   Status   `json:"status"`
	Scope    Scope    `json:"scope"`
	Message  string   `json:"message"`
	Next     []string `json:"next,omitempty"` // concrete commands or steps
	Category string   `json:"category"`       // registry, secrets, dns, services, ingress, tls
}

// Failed reports whether any check failed.
func Failed(checks []Check) bool {
	for _, c := range checks {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

// Summary counts the outcomes: "3 passed, 1 failed, 1 warning, 0 skipped".
func Summary(checks []Check) string {
	n := map[Status]int{}
	for _, c := range checks {
		n[c.Status]++
	}
	return fmt.Sprintf("%d passed, %d failed, %d warning, %d skipped", n[Pass], n[Fail], n[Warn], n[Skip])
}
