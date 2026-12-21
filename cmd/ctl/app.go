package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func appCmd(server string, args []string) {
	usage := func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl app <list|releases NAME|export NAME|cancel NAME|detach NAME|rm NAME [--yes]>")
		os.Exit(exitUsage)
	}
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("app list", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		appListCmd(server)
	case "releases":
		fs := flag.NewFlagSet("app releases", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			usage()
		}
		appReleasesCmd(server, fs.Arg(0))
	case "export":
		fs := flag.NewFlagSet("app export", flag.ExitOnError)
		release := fs.Uint("release", 0, "release to write (default: the live one)")
		output := fs.String("output", "", "write to this file instead of stdout")
		rest, name := args[1:], ""
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			name, rest = rest[0], rest[1:]
		}
		_ = fs.Parse(rest)
		if name == "" && fs.NArg() == 1 {
			name = fs.Arg(0)
		}
		if name == "" {
			usage()
		}
		appExportCmd(server, name, uint32(*release), *output)
	case "cancel":
		fs := flag.NewFlagSet("app cancel", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			usage()
		}
		appCancelCmd(server, fs.Arg(0))
	case "detach":
		fs := flag.NewFlagSet("app detach", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			usage()
		}
		appDetachCmd(server, fs.Arg(0))
	case "rm":
		fs := flag.NewFlagSet("app rm", flag.ExitOnError)
		yes := fs.Bool("yes", false, "really remove; without it the command only lists")
		timeout := fs.Duration("timeout", defaultWaitTimeout, "how long to wait for it to be gone")
		rest, name := args[1:], ""
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			name, rest = rest[0], rest[1:]
		}
		_ = fs.Parse(rest)
		if name == "" && fs.NArg() == 1 {
			name = fs.Arg(0)
		}
		if name == "" {
			usage()
		}
		appRemoveCmd(server, name, *yes, *timeout)
	default:
		usage()
	}
}

// appExportCmd writes a release as a Compose file. It can hold credentials
// kept in environment variables, so a file it creates is private.
func appExportCmd(server, name string, release uint32, output string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.ExportApp(c, &gen.ExportAppRequest{App: name, Number: release})
	if err != nil {
		die("export app: %v", err)
	}
	if output != "" {
		if err := os.WriteFile(output, []byte(resp.Compose), 0o600); err != nil {
			fail(exitError, "export app: %v", err)
		}
		report(resp, "wrote release %d of %s to %s\n", resp.Release.Number, name, output)
		return
	}
	if !emit(resp) {
		fmt.Print(resp.Compose)
	}
}

func appDetachCmd(server, name string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.DetachApp(c, &gen.DetachAppRequest{App: name})
	if err != nil {
		die("detach app: %v", err)
	}
	report(resp, "detached %s; these keep running and are yours to manage: %s\n", name, strings.Join(resp.Objects, ", "))
}

// appRemoveCmd lists what would go, and removes it only with --yes.
func appRemoveCmd(server, name string, yes bool, timeout time.Duration) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	plan, err := client.RemoveApp(c, &gen.RemoveAppRequest{App: name, DryRun: true})
	if err != nil {
		die("remove app: %v", err)
	}
	if !yes {
		fail(exitUsage, "nothing removed. Removing %s would delete: %s. Run again with --yes", name, strings.Join(plan.Objects, "; "))
	}
	if !jsonOutput {
		fmt.Printf("removing %s: %s\n", name, strings.Join(plan.Objects, "; "))
	}
	resp, err := client.RemoveApp(c, &gen.RemoveAppRequest{App: name})
	if err != nil {
		die("remove app: %v", err)
	}
	wctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	for {
		_, err := client.ListReleases(wctx, &gen.ListReleasesRequest{App: name})
		if status.Code(err) == codes.NotFound {
			break
		}
		select {
		case <-wctx.Done():
			fail(exitWaiting, "%s is still being removed; the cluster keeps at it", name)
		case <-time.After(waitPoll):
		}
	}
	report(resp, "removed %s\n", name)
}

func appCancelCmd(server, name string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	r, err := client.CancelRelease(c, &gen.CancelReleaseRequest{App: name})
	if err != nil {
		die("cancel deploy: %v", err)
	}
	report(r, "cancelled release %d of %s; nothing is rolled back\n", r.Number, name)
}

func appListCmd(server string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.ListApps(c, &gen.ListAppsRequest{})
	if err != nil {
		die("list apps: %v", err)
	}
	if emit(resp) {
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLIVE\tLATEST\tSTATUS\tDOMAIN\tAGE")
	for _, a := range resp.Apps {
		live := "-"
		if a.Live != 0 {
			live = fmt.Sprint(a.Live)
		}
		state := a.Latest.GetStatus()
		if a.State != "" {
			state = a.State
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", a.Name, live, a.Latest.GetNumber(), state, a.Domain, fmtAge(a.CreatedAt))
	}
	_ = tw.Flush()
}

func appReleasesCmd(server, name string) {
	conn, client := dial(server)
	defer conn.Close()
	c, cancel := reqCtx()
	defer cancel()
	resp, err := client.ListReleases(c, &gen.ListReleasesRequest{App: name})
	if err != nil {
		die("list releases: %v", err)
	}
	if emit(resp) {
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "RELEASE\tSTATUS\tAGE\tCOMMIT\tIMAGE\tNOTE")
	for _, r := range resp.Releases {
		number := fmt.Sprint(r.Number)
		if r.Current {
			number += " *"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", number, r.Status, fmtAge(r.CreatedAt), r.Commit, r.Image, releaseNote(r))
	}
	_ = tw.Flush()
}

func releaseNote(r *gen.Release) string {
	switch {
	case r.Error != "":
		return r.Error
	case r.RollbackOf != 0:
		return fmt.Sprintf("restores release %d", r.RollbackOf)
	}
	return ""
}
