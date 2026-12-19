package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

// Cause is a reading of an ACME failure message.
type Cause struct {
	Scope   Scope
	Meaning string
	Next    []string
}

// ClassifyACMEError explains a certificate authority's failure message. It
// reads the text only: it does not know the provider's configuration, and says
// what the message points to rather than claiming to have found the cause.
func ClassifyACMEError(msg string) Cause {
	m := strings.ToLower(msg)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(m, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("ratelimited", "rate limit", "too many"):
		return Cause{External, "Let's Encrypt is rate limiting this domain; retrying sooner makes it worse",
			[]string{"wait until the retry time shown by: ctl domain status NAME", "use --directory staging while testing"}}
	case has("nxdomain", "no valid a records", "no valid ip addresses", "dns problem"):
		return Cause{External, "the domain has no public DNS record the CA could use",
			[]string{"create an A (or AAAA) record for the domain pointing at this cluster's public address, then wait for it to propagate"}}
	case has("timeout during connect", "connection timed out", "i/o timeout", "context deadline"):
		return Cause{External, "the CA could not connect to port 80 before timing out; a firewall or security group at the provider or host usually drops it, and this tool cannot see or change that",
			[]string{"allow inbound TCP 80 (and 443) to the host at the provider's firewall and the host firewall", "re-run: ctl doctor --domain NAME"}}
	case has("connection refused"):
		return Cause{External, "the CA reached the host but nothing listens on port 80; the host proxy is stopped or forwards to the wrong port",
			[]string{"check the host HAProxy: sudo systemctl status haproxy", "re-run: ctl doctor --domain NAME"}}
	case has("400", "bad request"):
		return Cause{Cluster, "the CA's request was answered with HTTP 400; a host HAProxy sending the PROXY protocol to an ingressd that does not accept it does exactly this",
			[]string{"run: ctl doctor   # see the proxy-protocol check"}}
	case has("invalid response", "unauthorized", "404", "wrong"):
		return Cause{Cluster, "the CA reached a server on port 80 but the challenge answer was missing or different; the request may be reaching a different server than ingressd",
			[]string{"check that the domain's DNS record points at this cluster, not an older host", "re-run: ctl doctor --domain NAME"}}
	}
	return Cause{Cluster, "the failure is not one this tool recognizes; the message above is the CA's own", []string{"ctl domain status NAME"}}
}

// HTTPProbe is the result of asking a domain's port 80 for a path ingressd
// does not serve.
type HTTPProbe struct {
	Addrs  []string // the domain's addresses in public DNS
	DNSErr string
	Status int    // HTTP status, 0 when no response
	Err    string // dial or read failure
	Kind   string // "timeout", "refused", "reset" or "other" when Err is set
}

// Resolver looks a name up; tests replace it.
type Resolver func(ctx context.Context, name string) ([]string, error)

// ProbeHTTP01 resolves domain and requests an acme-challenge path on port 80.
// Any HTTP answer, even 404, shows that port 80 reaches a web server; the
// request comes from this node, so it cannot see a firewall that treats the
// internet differently from the cluster's own network.
func ProbeHTTP01(ctx context.Context, lookup Resolver, hc *http.Client, domain string) HTTPProbe {
	var p HTTPProbe
	addrs, err := lookup(ctx, domain)
	if err != nil || len(addrs) == 0 {
		if err != nil {
			p.DNSErr = err.Error()
		} else {
			p.DNSErr = "no addresses"
		}
		return p
	}
	p.Addrs = addrs
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+domain+"/.well-known/acme-challenge/orchestrator-doctor", nil)
	if err != nil {
		p.Err, p.Kind = err.Error(), "other"
		return p
	}
	resp, err := hc.Do(req)
	if err != nil {
		p.Err, p.Kind = err.Error(), classifyNetErr(err)
		return p
	}
	defer resp.Body.Close()
	p.Status = resp.StatusCode
	return p
}

func classifyNetErr(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET), strings.Contains(err.Error(), "EOF"):
		return "reset"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "other"
}

// CheckDomain judges one domain: its DNS record, what answers on port 80, and
// what the certificate authority last said. acmeError is the CA's last failure
// message for the domain, if any.
func CheckDomain(domain string, p HTTPProbe, acmeError string, acmeFailures uint32) Check {
	c := Check{ID: "acme", Category: "tls", Subject: domain, Scope: External}
	if p.DNSErr != "" {
		c.Status = Fail
		c.Message = "no public DNS record: " + p.DNSErr + ". Let's Encrypt cannot validate a name that does not resolve"
		c.Next = []string{"create an A (or AAAA) record for " + domain + " pointing at this cluster's public address"}
		return c
	}
	switch {
	case p.Err != "":
		c.Status = Fail
		switch p.Kind {
		case "timeout":
			c.Message = fmt.Sprintf("a request to http://%s/ (%s) timed out. Port 80 is probably blocked by a firewall or security group outside the cluster, which the orchestrator does not manage", domain, strings.Join(p.Addrs, ", "))
			c.Next = []string{"allow inbound TCP 80 and 443 to this host in the provider's firewall and the host's firewall", "re-run: ctl doctor --domain " + domain}
		case "refused":
			c.Message = fmt.Sprintf("%s refused the connection on port 80: nothing is listening there, or the host proxy is stopped", strings.Join(p.Addrs, ", "))
			c.Next = []string{"sudo systemctl status haproxy   # on the host that " + domain + " points at", "ctl doctor   # see the proxy-protocol check"}
		case "reset":
			c.Message = "the connection to port 80 was closed without an answer; a host HAProxy that sends the PROXY protocol to an ingressd that does not accept it does this"
			c.Next = []string{"ctl doctor   # see the proxy-protocol check"}
		default:
			c.Message = "request to port 80 failed: " + p.Err
		}
	case p.Status == http.StatusBadRequest:
		c.Status, c.Scope = Fail, Cluster
		c.Message = "port 80 answers HTTP 400 to an ordinary request; a PROXY protocol mismatch between the host HAProxy and ingressd looks exactly like this, and makes certificate issuance fail"
		c.Next = []string{"ctl doctor   # see the proxy-protocol check"}
	case p.Status == 0:
		c.Status = Fail
		c.Message = "no answer from port 80"
	default:
		c.Status = Pass
		c.Message = fmt.Sprintf("port 80 of %s answered HTTP %d (probed from this node: a provider firewall that blocks only outside traffic is not visible from here)", strings.Join(p.Addrs, ", "), p.Status)
	}
	if acmeError != "" {
		cause := ClassifyACMEError(acmeError)
		if c.Status == Pass {
			c.Status = Warn
		}
		c.Message += fmt.Sprintf("\nlast Let's Encrypt error (%d failed attempts): %s\nreading: %s", acmeFailures, acmeError, cause.Meaning)
		c.Next = append(c.Next, cause.Next...)
		if c.Status == Fail && cause.Scope == Cluster {
			c.Scope = Cluster
		}
	}
	return c
}
