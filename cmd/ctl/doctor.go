package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// doctorTimeout covers every probe the node makes: registries, OpenBao, port 80.
const doctorTimeout = 90 * time.Second

func doctorCmd(server string, args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	var images, domains stringList
	fs.Var(&images, "image", "an image the deployment will pull, to test registry access (repeatable)")
	fs.Var(&domains, "domain", "a domain that will need a certificate, to test HTTP-01 reachability (repeatable; default: every Let's Encrypt domain)")
	file := fs.String("f", "", "compose file whose images to test")
	secrets := fs.Bool("secrets", false, "the deployment uses secrets: OpenBao must be ready")
	haproxy := fs.String("haproxy-config", "", "host HAProxy configuration to read (default /etc/haproxy/haproxy.cfg)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl doctor [--image REF] [-f COMPOSE_FILE] [--domain NAME] [--secrets] [--haproxy-config PATH]")
		fmt.Fprintln(os.Stderr, "  Checks, read-only and from the node you are connected to, that what a deployment needs is")
		fmt.Fprintln(os.Stderr, "  in place: registry access, OpenBao, container DNS, service backends, the host HAProxy")
		fmt.Fprintln(os.Stderr, "  PROXY-protocol setting and HTTP-01 reachability. Exit 7 if any check fails.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fs.Usage()
		os.Exit(exitUsage)
	}

	all := slices.Clone(images)
	if *file != "" {
		data, err := os.ReadFile(*file)
		if err != nil {
			die("read %s: %v", *file, err)
		}
		services, err := types.ComposeServices(string(data))
		if err != nil {
			die("%s: %v", *file, err)
		}
		for _, svc := range services {
			if svc.Image != "" {
				all = append(all, svc.Image)
			}
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	resp, err := client.RunDoctor(c, &gen.RunDoctorRequest{Images: all, Domains: domains, NeedsSecrets: *secrets, HaproxyConfig: *haproxy})
	if err != nil {
		die("doctor: %v", err)
	}
	if emit(resp) {
		if !resp.Ok {
			os.Exit(exitFailed)
		}
		return
	}
	printDoctor(os.Stdout, resp)
	if !resp.Ok {
		os.Exit(exitFailed)
	}
}

func printDoctor(out io.Writer, resp *gen.RunDoctorResponse) {
	fmt.Fprintf(out, "Checked from node %s\n\n", fmtOrDash(resp.NodeId))
	failed, warned, passed, skipped := 0, 0, 0, 0
	for _, ck := range resp.Checks {
		tag := map[string]string{"pass": "PASS", "fail": "FAIL", "warn": "WARN", "skip": "SKIP"}[ck.Status]
		switch ck.Status {
		case "fail":
			failed++
		case "warn":
			warned++
		case "skip":
			skipped++
		default:
			passed++
		}
		where := ""
		if ck.Status == "fail" && ck.Scope == "external" {
			where = " (outside the cluster)"
		}
		fmt.Fprintf(out, "[%s] %s: %s%s\n", tag, ck.Subject, firstLine(ck.Message), where)
		for _, extra := range strings.Split(ck.Message, "\n")[1:] {
			fmt.Fprintf(out, "       %s\n", extra)
		}
		if ck.Status == "fail" || ck.Status == "warn" {
			for _, n := range ck.Next {
				fmt.Fprintf(out, "       → %s\n", n)
			}
		}
	}
	fmt.Fprintf(out, "\n%d passed, %d failed, %d warning, %d skipped\n", passed, failed, warned, skipped)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
