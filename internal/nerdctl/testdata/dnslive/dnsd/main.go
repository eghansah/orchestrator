// Command dnsd is a one-record DNS server for the live resolver test. It
// answers an A query for $NAME with $ANSWER and every other name with
// NXDOMAIN, like the node's svc.local resolver does for names it does not own.
package main

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/miekg/dns"
)

func main() {
	name, answer := strings.ToLower(os.Getenv("NAME"))+".", os.Getenv("ANSWER")
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		if strings.ToLower(q.Name) == name {
			if q.Qtype == dns.TypeA {
				m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 5}, A: net.ParseIP(answer)})
			}
		} else {
			m.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(m)
	})
	go func() { _ = (&dns.Server{Addr: ":53", Net: "tcp", Handler: h}).ListenAndServe() }()
	if err := (&dns.Server{Addr: ":53", Net: "udp", Handler: h}).ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
