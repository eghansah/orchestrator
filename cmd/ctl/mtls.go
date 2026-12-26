package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func mtlsCmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, groupUsage["mtls"])
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		mtlsStatusCmd(server, rest)
	case "set":
		mtlsSetCmd(server, rest)
	case "policy":
		mtlsPolicyCmd(server, rest)
	case "ca":
		mtlsCACmd(server, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl mtls: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func mtlsStatusCmd(server string, args []string) {
	fs := flag.NewFlagSet("mtls status", flag.ExitOnError)
	service := fs.String("service", "", "only this service")
	_ = fs.Parse(args)
	conn, client := dial(server)
	defer conn.Close()
	ctx, cancel := reqCtx()
	defer cancel()
	resp, err := client.GetMTLS(ctx, &gen.GetMTLSRequest{Service: *service})
	if err != nil {
		die("mtls status: %v", err)
	}
	printMTLS(resp)
}

func printMTLS(r *gen.MTLSReport) {
	if emit(r) {
		return
	}
	fmt.Printf("Configured: mode %s, opt-outs %s, default callers %s, certificates %s (renewed %s before expiry)\n",
		r.Mode, map[bool]string{true: "prohibited", false: "allowed"}[r.ProhibitOptOut], r.DefaultCallers,
		time.Duration(r.CertTtlSeconds)*time.Second, time.Duration(r.RenewBeforeSeconds)*time.Second)
	for _, ca := range r.Cas {
		state := "trusted"
		if ca.Signing {
			state = "signing"
		}
		fmt.Printf("CA %s: %s, expires %s\n", ca.Id, state, time.Unix(ca.NotAfter, 0).Format(time.DateOnly))
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "\nSERVICE\tREPLICA\tNODE\tENFORCEMENT\tCALLERS\tCERT EXPIRES\tREASON")
	for _, s := range r.Services {
		callers := strings.Join(s.AllowedCallers, ",")
		if callers == "" {
			callers = "(none)"
		}
		for _, rep := range s.Replicas {
			expires := "-"
			if rep.CertNotAfter != 0 {
				expires = time.Unix(rep.CertNotAfter, 0).Format(time.RFC3339)
			}
			reason := rep.Reason
			if rep.RenewalError != "" {
				reason = strings.TrimPrefix(reason+"; renewal failing: "+rep.RenewalError, "; ")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Service, rep.Name, rep.NodeId, rep.Enforcement, callers, expires, reason)
		}
	}
	_ = tw.Flush()
}

func mtlsSetCmd(server string, args []string) {
	fs := flag.NewFlagSet("mtls set", flag.ExitOnError)
	mode := fs.String("mode", "", "off|permissive|strict")
	prohibit := fs.Bool("prohibit-opt-out", false, "forbid services from accepting plaintext (=false to lift)")
	callers := fs.String("default-callers", "", "any|none, for services without their own list")
	ttl := fs.Duration("cert-ttl", 0, "certificate lifetime, such as 24h")
	renew := fs.Duration("renew-before", 0, "renew this long before expiry")
	wait := fs.Bool("wait", false, "return only once every protectable replica matches the mode")
	timeout := fs.Duration("timeout", defaultWaitTimeout, "how long --wait allows")
	_ = fs.Parse(args)
	req := &gen.SetMTLSSettingsRequest{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			req.Mode = mode
		case "prohibit-opt-out":
			req.ProhibitOptOut = prohibit
		case "default-callers":
			req.DefaultCallers = callers
		case "cert-ttl":
			v := int64(ttl.Seconds())
			req.CertTtlSeconds = &v
		case "renew-before":
			v := int64(renew.Seconds())
			req.RenewBeforeSeconds = &v
		}
	})
	conn, client := dial(server)
	defer conn.Close()
	ctx, cancel := reqCtx()
	defer cancel()
	resp, err := client.SetMTLSSettings(ctx, req)
	if err != nil {
		die("mtls set: %v", err)
	}
	if *wait {
		deadline := time.Now().Add(*timeout)
		for pending := unsettled(resp); len(pending) > 0; pending = unsettled(resp) {
			if time.Now().After(deadline) {
				fail(exitWaiting, "the setting is stored, but these replicas do not match it yet: %s", strings.Join(pending, ", "))
			}
			time.Sleep(waitPoll)
			ctx, cancel := reqCtx()
			next, err := client.GetMTLS(ctx, &gen.GetMTLSRequest{})
			cancel()
			if err == nil {
				resp = next
			}
		}
	}
	printMTLS(resp)
}

// unsettled names the replicas whose enforcement does not yet match the mode.
// Unsupported ones never will, and are not waited for.
func unsettled(r *gen.MTLSReport) []string {
	var out []string
	for _, s := range r.Services {
		for _, rep := range s.Replicas {
			ok := rep.Enforcement == "unsupported"
			switch r.Mode {
			case "off":
				ok = ok || rep.Reason == "cluster mTLS mode is off"
			case "permissive":
				ok = ok || rep.Enforcement == "permissive" || rep.Enforcement == "opted-out"
			case "strict":
				ok = ok || rep.Enforcement == "enforced" || rep.Enforcement == "opted-out"
			}
			if !ok {
				out = append(out, rep.Name)
			}
		}
	}
	return out
}

func mtlsPolicyCmd(server string, args []string) {
	fs := flag.NewFlagSet("mtls policy", flag.ExitOnError)
	optOut := fs.Bool("opt-out", false, "accept inbound plaintext (=false to enforce again)")
	callers := fs.String("callers", "", "comma-separated services allowed to call; \"ingress\" for the ingress, \"*\" for any workload, \"\" for nobody")
	useDefault := fs.Bool("default-callers", false, "drop the service's caller list and use the cluster default")
	proxyProtocol := fs.Bool("proxy-protocol", false, "send PROXY v2 to the application, which must support it")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl mtls policy SERVICE [flags]")
		fs.PrintDefaults()
	}
	service, flagArgs := splitName(args)
	_ = fs.Parse(flagArgs)
	if service == "" {
		fs.Usage()
		os.Exit(exitUsage)
	}
	req := &gen.SetMTLSPolicyRequest{Service: service}
	fs.Visit(func(f *flag.Flag) {
		yes, no := true, false
		switch f.Name {
		case "opt-out":
			req.InboundOptOut = optOut
		case "proxy-protocol":
			req.ProxyProtocol = proxyProtocol
		case "callers":
			req.RestrictCallers = &yes
			for c := range strings.SplitSeq(*callers, ",") {
				if c = strings.TrimSpace(c); c != "" {
					req.AllowedCallers = append(req.AllowedCallers, c)
				}
			}
		case "default-callers":
			if *useDefault {
				req.RestrictCallers = &no
			}
		}
	})
	conn, client := dial(server)
	defer conn.Close()
	ctx, cancel := reqCtx()
	defer cancel()
	resp, err := client.SetMTLSPolicy(ctx, req)
	if err != nil {
		die("mtls policy: %v", err)
	}
	printMTLS(resp)
}

func mtlsCACmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl mtls ca <add|activate ID|retire ID>")
		os.Exit(exitUsage)
	}
	req := &gen.RotateMTLSCARequest{Action: args[0]}
	if len(args) > 1 {
		req.CaId = args[1]
	}
	conn, client := dial(server)
	defer conn.Close()
	ctx, cancel := reqCtx()
	defer cancel()
	resp, err := client.RotateMTLSCA(ctx, req)
	if err != nil {
		die("mtls ca: %v", err)
	}
	printMTLS(resp)
}
