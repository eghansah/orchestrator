// Package discovery serves the cluster's internal DNS zones.
package discovery

import (
	"bufio"
	"net"
	"os"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/miekg/dns"
)

// Handler builds an immutable DNS snapshot. Callers can swap it atomically
// without closing listeners or interrupting queries already in progress.
func Handler(cfg proxycfg.Config) dns.Handler {
	table := make(map[string]proxycfg.Entry, len(cfg.Entries))
	for _, e := range cfg.Entries {
		table[strings.ToLower(e.ServiceName)] = e
	}
	meshTable := make(map[string][]string, len(cfg.MeshEntries))
	for _, e := range cfg.MeshEntries {
		meshTable[strings.ToLower(e.Name)] = append([]string(nil), e.MeshIPs...)
	}
	mux := dns.NewServeMux()
	mux.HandleFunc("svc.local.", makeSvcLocalHandler(table))
	mux.HandleFunc("mesh.", makeMeshHandler(meshTable))
	mux.HandleFunc(".", func(w dns.ResponseWriter, r *dns.Msg) { handleForward(w, r, cfg.DNSUpstream) })
	return mux
}

func makeSvcLocalHandler(table map[string]proxycfg.Entry) dns.HandlerFunc {
	return func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true

		if len(r.Question) == 0 {
			_ = w.WriteMsg(m)
			return
		}

		q := r.Question[0]
		qname := strings.ToLower(q.Name) // e.g. "api.myapp.svc.local."

		// Strip ".svc.local." suffix → "api.myapp"
		label := strings.TrimSuffix(qname, ".svc.local.")

		switch q.Qtype {
		case dns.TypeA:
			if e, ok := table[label]; ok {
				for _, address := range serviceIPs(e) {
					if ip := net.ParseIP(address).To4(); ip != nil {
						m.Answer = append(m.Answer, &dns.A{
							Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10},
							A:   ip,
						})
					}
				}
			}

		case dns.TypeSRV:
			// _<service>._tcp.svc.local. → strip "_" and "._tcp"
			svcPart := strings.TrimPrefix(label, "_")
			svcPart = strings.TrimSuffix(svcPart, "._tcp")
			if e, ok := table[svcPart]; ok {
				target := e.ServiceName + ".svc.local."
				m.Answer = append(m.Answer, &dns.SRV{
					Hdr:      dns.RR_Header{Name: q.Name, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: 10},
					Priority: 10,
					Weight:   100,
					Port:     uint16(e.SystemPort),
					Target:   target,
				})
				for _, address := range serviceIPs(e) {
					if ip := net.ParseIP(address).To4(); ip != nil {
						m.Extra = append(m.Extra, &dns.A{
							Hdr: dns.RR_Header{Name: target, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10},
							A:   ip,
						})
					}
				}
			}
		}

		lookup := label
		if q.Qtype == dns.TypeSRV {
			lookup = strings.TrimSuffix(strings.TrimPrefix(label, "_"), "._tcp")
		}
		if _, exists := table[lookup]; !exists {
			m.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(m)
	}
}

func serviceIPs(e proxycfg.Entry) []string {
	if len(e.NodeDataIPs) > 0 {
		return e.NodeDataIPs
	}
	return []string{e.NodeDataIP}
}

// makeMeshHandler returns a dns.HandlerFunc for the "mesh." zone. It answers
// A queries for "<workload>.mesh." with all live mesh IPs of that workload,
// implementing simple multi-A round-robin across replica instances.
func makeMeshHandler(table map[string][]string) dns.HandlerFunc {
	return func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Authoritative = true

		if len(r.Question) == 0 {
			_ = w.WriteMsg(m)
			return
		}

		q := r.Question[0]
		qname := strings.ToLower(q.Name) // e.g. "web.mesh."
		label := strings.TrimSuffix(qname, ".mesh.")

		if q.Qtype == dns.TypeA {
			if ips, ok := table[label]; ok {
				for _, ipStr := range ips {
					if ip := net.ParseIP(ipStr).To4(); ip != nil {
						m.Answer = append(m.Answer, &dns.A{
							Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 5},
							A:   ip,
						})
					}
				}
			}
		}

		if _, exists := table[label]; !exists {
			m.Rcode = dns.RcodeNameError // NXDOMAIN
		}
		_ = w.WriteMsg(m)
	}
}

// handleForward proxies non-svc.local queries to upstream nameservers.
func handleForward(w dns.ResponseWriter, r *dns.Msg, upstream string) {
	client := &dns.Client{Timeout: 4 * time.Second}
	var upstreams []string
	if upstream != "" {
		upstreams = []string{upstream}
	} else {
		upstreams = readUpstreams()
	}
	for _, ns := range upstreams {
		resp, _, err := client.Exchange(r, ns)
		if err == nil && resp.Truncated {
			tcpClient := &dns.Client{Net: "tcp", Timeout: 4 * time.Second}
			resp, _, err = tcpClient.Exchange(r, ns)
		}
		if err != nil {
			continue
		}
		resp.Id = r.Id
		_ = w.WriteMsg(resp)
		return
	}
	m := new(dns.Msg)
	m.SetReply(r)
	m.Rcode = dns.RcodeServerFailure
	_ = w.WriteMsg(m)
}

func readUpstreams() []string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return []string{"8.8.8.8:53"}
	}
	defer f.Close()
	var servers []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "nameserver") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			servers = append(servers, net.JoinHostPort(fields[1], "53"))
		}
	}
	if len(servers) == 0 {
		return []string{"8.8.8.8:53"}
	}
	return servers
}
