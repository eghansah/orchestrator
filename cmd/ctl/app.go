package main

import (
	"flag"
	"fmt"
	"os"
	"text/tabwriter"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func appCmd(server string, args []string) {
	usage := func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl app <list|releases NAME|cancel NAME>")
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
	case "cancel":
		fs := flag.NewFlagSet("app cancel", flag.ExitOnError)
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			usage()
		}
		appCancelCmd(server, fs.Arg(0))
	default:
		usage()
	}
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
	fmt.Fprintln(tw, "NAME\tLIVE\tLATEST\tSTATUS\tAGE")
	for _, a := range resp.Apps {
		live := "-"
		if a.Live != 0 {
			live = fmt.Sprint(a.Live)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", a.Name, live, a.Latest.GetNumber(), a.Latest.GetStatus(), fmtAge(a.CreatedAt))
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
