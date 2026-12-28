package doctor

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// SendProxyLines returns the lines of a HAProxy configuration that send the
// PROXY protocol to a server at addr (host:port, loopback aliases treated as
// one). Only `server` lines are read, which is where `send-proxy` belongs.
func SendProxyLines(haproxyCfg, addr string) (sending, plain []string) {
	want := normalizeAddr(addr)
	sc := bufio.NewScanner(strings.NewReader(haproxyCfg))
	// send-proxy on a default-server line holds for the rest of its section.
	byDefault := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "defaults", "frontend", "backend", "listen":
			byDefault = false
		case "default-server":
			byDefault = byDefault || slices.ContainsFunc(f[1:], sendsProxy)
		}
		if len(f) < 3 || f[0] != "server" || normalizeAddr(f[2]) != want {
			continue
		}
		if byDefault || slices.ContainsFunc(f[3:], sendsProxy) {
			sending = append(sending, line)
		} else {
			plain = append(plain, line)
		}
	}
	return sending, plain
}

func sendsProxy(option string) bool { return strings.HasPrefix(option, "send-proxy") }

func normalizeAddr(a string) string {
	host, port, err := net.SplitHostPort(a)
	if err != nil {
		return a
	}
	switch host {
	case "", "localhost", "::1", "0.0.0.0":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// ProxyProbe is what ingressd's listener does with each kind of first bytes.
type ProxyProbe struct {
	Plain     bool   // answered a request with no PROXY header
	WithProxy bool   // answered a request sent behind a PROXY v1 header
	Err       string // the listener could not be reached
}

// Dialer opens connections; tests replace it.
type Dialer func(ctx context.Context, network, addr string) (net.Conn, error)

// ProbeProxyProtocol sends one HTTP request to addr twice: as is, and behind
// a PROXY v1 header. HAProxy answers a request it can parse with any HTTP
// status; when the first bytes are not what the bind expects it answers 400 or
// closes the connection.
func ProbeProxyProtocol(ctx context.Context, dial Dialer, addr string) ProxyProbe {
	req := "GET /.well-known/orchestrator-doctor HTTP/1.0\r\nHost: doctor.invalid\r\n\r\n"
	try := func(prefix string) (ok bool, err error) {
		conn, err := dial(ctx, "tcp", addr)
		if err != nil {
			return false, err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Write([]byte(prefix + req)); err != nil {
			return false, nil
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "HTTP/") {
			return false, nil
		}
		f := strings.Fields(line)
		return len(f) >= 2 && f[1] != "400", nil
	}
	var p ProxyProbe
	plain, err := try("")
	if err != nil {
		p.Err = err.Error()
		return p
	}
	proxied, err := try("PROXY TCP4 192.0.2.1 192.0.2.2 40000 80\r\n")
	if err != nil {
		p.Err = err.Error()
		return p
	}
	p.Plain, p.WithProxy = plain, proxied
	return p
}

// CheckProxyProtocol compares what the host HAProxy sends with what ingressd
// accepts. hostCfg is the host HAProxy configuration, or "" when it cannot be
// read from here.
func CheckProxyProtocol(addr string, probe ProxyProbe, hostCfg string, cfgPath string) Check {
	c := Check{ID: "proxy-protocol", Category: "ingress", Subject: "ingressd " + addr, Scope: External}
	if probe.Err != "" {
		c.Status, c.Scope = Fail, Cluster
		c.Message = "cannot connect to ingressd at " + addr + ": " + probe.Err
		c.Next = []string{"ctl status   # is ingressd running on the leader's node?", "nerdctl --namespace orchestrator-system ps   # on that node"}
		return c
	}
	sending, plain := SendProxyLines(hostCfg, addr)
	hostKnown := hostCfg != ""

	switch {
	case probe.Plain && !probe.WithProxy:
		c.Message = "ingressd accepts plain HTTP and does not accept the PROXY protocol"
		if len(sending) > 0 {
			c.Status = Fail
			c.Message += fmt.Sprintf(", but %s sends it: %s. Every request through the host proxy gets HTTP 400, including Let's Encrypt's", cfgPath, sending[0])
			c.Next = []string{"remove send-proxy from the ingressd server lines in " + cfgPath + " and reload: sudo systemctl reload haproxy",
				"or keep send-proxy and turn the PROXY protocol back on: remove --ingressd-proxy-protocol=false from the orchestrator on this node (or re-run install.sh with --ingressd-proxy-protocol)"}
			return c
		}
		c.Status = Pass
		if !hostKnown {
			c.Message += "; the host HAProxy configuration is not readable from here, so make sure its server lines for " + addr + " have no send-proxy"
			c.Status = Warn
		}
	case !probe.Plain && probe.WithProxy:
		c.Message = "ingressd accepts only the PROXY protocol"
		if hostKnown && len(sending) == 0 {
			c.Status = Fail
			c.Message += fmt.Sprintf(", but the server lines for it in %s do not send it, so requests get HTTP 400", cfgPath)
			if len(plain) > 0 {
				c.Message += ": " + plain[0]
			}
			c.Next = []string{"add send-proxy-v2 to the ingressd server lines in " + cfgPath + " and reload: sudo systemctl reload haproxy",
				"or, if the proxy cannot send it, restart the orchestrator on this node with --ingressd-proxy-protocol=false"}
			return c
		}
		c.Status = Pass
		if !hostKnown {
			c.Status = Warn
			c.Message += "; the host HAProxy configuration is not readable from here, so make sure its server lines for " + addr + " have send-proxy"
		}
	case probe.Plain && probe.WithProxy:
		c.Status = Pass
		c.Message = "ingressd answers with and without the PROXY protocol"
	default:
		c.Status, c.Scope = Fail, Cluster
		c.Message = "ingressd accepted the connection but answered neither plain HTTP nor the PROXY protocol"
		c.Next = []string{"nerdctl --namespace orchestrator-system logs ingressd   # on the leader's node"}
	}
	return c
}
