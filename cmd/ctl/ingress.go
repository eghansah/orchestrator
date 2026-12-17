package main

import (
	"flag"
	"fmt"
	"os"
	"text/tabwriter"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func ingressCmd(server string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: ctl ingress <list|create|delete> [flags]")
		os.Exit(exitUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		ingressListCmd(server, rest)
	case "create":
		ingressCreateCmd(server, rest)
	case "delete":
		ingressDeleteCmd(server, rest)
	default:
		fmt.Fprintf(os.Stderr, "ctl ingress: unknown subcommand %q\n", sub)
		os.Exit(exitUsage)
	}
}

func ingressListCmd(server string, args []string) {
	fs := flag.NewFlagSet("ingress list", flag.ExitOnError)
	_ = fs.Parse(args)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.ListIngress(c, &gen.ListIngressRequest{})
	if err != nil {
		die("list ingress: %v", err)
	}
	if emit(resp) {
		return
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tHOST\tPATH\tSTRIP\tCONTAINER FQDN\tPORT\tSYSTEM PORT\tRESPONSE TIMEOUT\tAGE")
	sortByName(resp.Rules, func(r *gen.IngressRule) string { return r.Host + " " + r.PathPrefix })
	for _, r := range resp.Rules {
		name := fmtOrDash(r.Name)
		host := fmtOrDash(r.Host)
		path := r.PathPrefix
		if path == "" {
			path = "/"
		}
		strip := "no"
		if r.StripPrefix {
			strip = "yes"
		}
		timeout := "30s (default)"
		if r.ResponseTimeoutSeconds > 0 {
			timeout = fmt.Sprintf("%ds", r.ResponseTimeoutSeconds)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			r.Id, name, host, path, strip, r.ContainerFqdn, r.ContainerPort, r.SystemPort, timeout, fmtAge(r.CreatedAt),
		)
	}
	_ = tw.Flush()
}

func ingressCreateCmd(server string, args []string) {
	fs := flag.NewFlagSet("ingress create", flag.ExitOnError)
	name := fs.String("name", "", "optional short DNS label, e.g. \"api\" — resolves at <name>.svc.local")
	host := fs.String("host", "", "Host header to match (empty = match all)")
	path := fs.String("path", "/", "URL path prefix to match")
	stripPrefix := fs.Bool("strip-prefix", false, "strip path prefix before forwarding to backend")
	fqdn := fs.String("fqdn", "", "container FQDN: \"workload\" or \"service.workload\"")
	port := fs.Uint("port", 0, "container port to route to")
	responseTimeout := fs.Uint("response-timeout", 0, "backend response timeout in seconds (default 30; maximum 86400)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl ingress create --fqdn FQDN --port PORT [--name NAME] [--host HOST] [--path PREFIX] [--strip-prefix] [--response-timeout SECONDS]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if *fqdn == "" {
		fmt.Fprintln(os.Stderr, "error: --fqdn is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if *port == 0 {
		fmt.Fprintln(os.Stderr, "error: --port is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if *responseTimeout > 86400 {
		die("--response-timeout must be at most 86400 seconds")
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()

	resp, err := client.CreateIngress(c, &gen.CreateIngressRequest{
		Name:                   *name,
		Host:                   *host,
		PathPrefix:             *path,
		StripPrefix:            *stripPrefix,
		ContainerFqdn:          *fqdn,
		ContainerPort:          uint32(*port),
		ResponseTimeoutSeconds: uint32(*responseTimeout),
	})
	if err != nil {
		die("create ingress: %v", err)
	}
	if !resp.Accepted {
		fail(exitRejected, "rejected: %s", resp.Reason)
	}
	report(resp, "created web service %s (system port %d)\n", resp.RuleId, resp.SystemPort)
}

func ingressDeleteCmd(server string, args []string) {
	fs := flag.NewFlagSet("ingress delete", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl ingress delete RULE_ID [RULE_ID...]")
	}
	_ = fs.Parse(args)

	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "error: at least one RULE_ID is required")
		fs.Usage()
		os.Exit(exitUsage)
	}

	conn, client := dial(server)
	defer conn.Close()

	for _, id := range fs.Args() {
		c, cancel := reqCtx()
		resp, err := client.DeleteIngress(c, &gen.DeleteIngressRequest{RuleId: id})
		cancel()
		if err != nil {
			die("delete ingress %s: %v", id, err)
		}
		if !resp.Accepted {
			fail(exitRejected, "rejected: %s", resp.Reason)
		}
		report(resp, "deleted %s\n", id)
	}
}
